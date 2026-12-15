package session

import (
	"maps"
	"net/netip"
	"slices"

	"google.golang.org/protobuf/proto"
	"lab4/game"
	p "lab4/protocol"
)

// sendState отправляет участнику копию снимка и возвращает номер сообщения для отслеживания ACK.
func (n *Node) sendState(addr netip.AddrPort, id int32) int64 {
	m := n.packet(id)
	if m == nil {
		return -1
	}
	// Движок меняет состояние на месте. Сохраняем копию, чтобы при повторе ушёл тот же снимок.
	m.Type = &p.GameMessage_State{State: &p.GameMessage_StateMsg{State: proto.Clone(n.engine.State).(*p.GameState)}}
	if !n.track(addr, m) {
		return -1
	}
	return m.GetMsgSeq()
}

// broadcast рассылает текущий снимок каждому подключённому соседу, включая наблюдателей.
func (n *Node) broadcast() {
	n.State = n.engine.State
	for a, s := range n.peers {
		if s.id > 0 {
			n.sendState(a, s.id)
			if n.engine == nil {
				return
			}
		}
	}
}

// publish сообщает о назначении заместителя или смене ведущего, затем рассылает обновлённый
// снимок.
func (n *Node) publish(previousDeputy int32, takeover bool) {
	n.State = n.engine.State
	for a, s := range n.peers {
		if s.id <= 0 {
			continue
		}
		pl := player(n.State, s.id)
		if !takeover && (pl.GetRole() != p.NodeRole_DEPUTY || s.id == previousDeputy) {
			continue
		}
		m := n.packet(s.id)
		if m == nil {
			return
		}
		m.Type = &p.GameMessage_NodeRoleChange{NodeRoleChange: &p.GameMessage_NodeRoleChangeMsg{SenderRole: p.NodeRole_MASTER.Enum(), ReceiverRole: pl.GetRole().Enum(), StateOrder: proto.Int32(n.State.GetStateOrder())}}
		if !n.track(a, m) {
			if n.engine == nil {
				return
			}
			// До освобождения места достаточно последнего назначения для этого участника.
			s.roleUpdate = m
		} else {
			s.roleUpdate = nil
		}
	}
	n.broadcast()
}

// remove удаляет отключившегося участника, прекращает повторы к нему и публикует новый состав
// игры.
func (n *Node) remove(from netip.AddrPort, s *peer) {
	oldDeputy := rolePlayer(n.State, p.NodeRole_DEPUTY).GetId()
	if err := n.engine.Remove(s.id); err != nil {
		n.Abort(err.Error())
		return
	}
	s.id = 0
	s.roleUpdate = nil
	clear(s.pending)
	n.publish(oldDeputy, false)
}

// promote восстанавливает движок заместителя из последнего снимка, удаляет прежнего ведущего и
// объявляет о принятии управления.
func (n *Node) promote() {
	old := rolePlayer(n.State, p.NodeRole_MASTER)
	if old == nil || n.Config == nil {
		n.Abort("Нет снимка для продолжения игры")
		return
	}
	g, err := game.Restore(n.Config, n.State)
	if err == nil {
		err = g.Remove(old.GetId())
	}
	if err != nil {
		n.Abort(err.Error())
		return
	}
	if g.Player(n.ID).GetRole() != p.NodeRole_MASTER {
		n.Abort("В последнем снимке другой заместитель")
		return
	}
	oldPeer := n.peers[n.Master]
	// После смены роли свои неподтверждённые команды применяем к локальному движку.
	commands := oldPeer.commands()
	if oldPeer != nil && oldPeer.renewStatus != nil {
		commands = append(commands, &p.GameMessage{Type: &p.GameMessage_PlayerStatusChange{PlayerStatusChange: oldPeer.renewStatus}})
		oldPeer.renewStatus = nil
	}
	if oldPeer != nil {
		oldPeer.id = 0
		clear(oldPeer.pending)
		oldPeer.waiting = nil
	}
	n.engine, n.State, n.role, n.Config, n.Master = g, g.State, p.NodeRole_MASTER, g.Config, netip.AddrPort{}
	n.Phase = "active"
	for _, pl := range g.State.GetPlayers().GetPlayers() {
		if pl.GetId() == n.ID {
			continue
		}
		s := n.alloc(endpoint(pl))
		if s == nil {
			n.Abort("Исчерпан лимит адресов")
			return
		}
		s.id, s.seen = pl.GetId(), n.now()
	}
	n.nextMove = n.now().Add(n.interval())
	n.publish(0, true)
	for _, m := range commands {
		if n.engine == nil {
			return
		}
		if change := m.GetPlayerStatusChange(); change != nil {
			if err := n.Status(change.GetStatus()); err != nil {
				n.Notice = err.Error()
			}
		} else if steer := m.GetSteer(); steer != nil {
			n.engine.Steer(n.ID, steer.GetDirection(), m.GetMsgSeq())
		}
	}
}

// commands возвращает команды в порядке отправки, включая ожидающие свободного места.
func (s *peer) commands() []*p.GameMessage {
	if s == nil {
		return nil
	}
	var commands []*p.GameMessage
	for _, seq := range slices.Sorted(maps.Keys(s.pending)) {
		m := s.pending[seq].msg
		if m.GetPing() == nil {
			commands = append(commands, m)
		}
	}
	return append(commands, s.waiting...)
}

// flush отправляет отложенные команды по мере освобождения мест в очереди повторов.
func (n *Node) flush(addr netip.AddrPort, s *peer) {
	for len(s.waiting) > 0 {
		m := s.waiting[0]
		if !n.track(addr, m) {
			return
		}
		s.waiting = s.waiting[1:]
	}
	n.reconcile(addr, s)
	if s.roleUpdate != nil && n.track(addr, s.roleUpdate) {
		s.roleUpdate = nil
	}
}

// switchMaster переключает клиента на известного заместителя и перенаправляет ему ожидающие
// игровые запросы.
func (n *Node) switchMaster(d *p.GamePlayer) {
	old := n.peers[n.Master]
	addr := endpoint(d)
	s := n.alloc(addr)
	if s == nil {
		n.Abort("Исчерпан лимит адресов")
		return
	}
	n.Master = addr
	s.id, s.seen = d.GetId(), n.now()
	if old == nil {
		return
	}
	s.renewStatus, old.renewStatus = old.renewStatus, nil
	s.waiting = old.commands()
	for _, m := range s.waiting {
		m.ReceiverId = proto.Int32(s.id)
	}
	old.id = 0
	clear(old.pending)
	old.waiting = nil
	n.flush(addr, s)
}

// loss обрабатывает потерю ведущего: заместитель принимает управление, обычный клиент ищет
// заместителя в снимке.
func (n *Node) loss() {
	if n.Phase == "leaving" {
		n.Abort("")
		return
	}
	if n.State == nil {
		n.Abort("Потеряна связь с ведущим")
		return
	}
	if n.role == p.NodeRole_DEPUTY {
		n.promote()
		return
	}
	d := rolePlayer(n.State, p.NodeRole_DEPUTY)
	if d == nil || !validEndpoint(endpoint(d)) || endpoint(d) == n.Master {
		n.Abort("Потеряна связь с ведущим и заместителем")
		return
	}
	n.switchMaster(d)
}
