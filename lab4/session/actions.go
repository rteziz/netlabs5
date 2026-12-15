package session

import (
	"errors"
	"net/netip"
	"time"

	p "lab4/protocol"
)

// Steer принимает поворот из интерфейса: ведущий записывает его в движок, клиент отправляет
// ведущему.
func (n *Node) Steer(d p.Direction) error {
	if n.Phase != "active" || n.State == nil || player(n.State, n.ID).GetStatus() != p.PlayerStatus_PLAYING {
		return errors.New("Вы не управляете змейкой")
	}
	if d < p.Direction_UP || d > p.Direction_RIGHT {
		return errors.New("Неизвестное направление")
	}
	if n.engine != nil {
		m := n.Envelope()
		if m == nil {
			return errors.New(n.Notice)
		}
		n.engine.Steer(n.ID, d, m.GetMsgSeq())
		return nil
	}
	m := n.packet(n.peers[n.Master].id)
	if m == nil {
		return errors.New(n.Notice)
	}
	m.Type = &p.GameMessage_Steer{Steer: &p.GameMessage_SteerMsg{Direction: d.Enum()}}
	if len(n.peers[n.Master].waiting) > 0 || !n.track(n.Master, m) {
		return errors.New("Очередь команд заполнена")
	}
	return nil
}

// Status запрашивает смену собственного статуса. На клиенте результат появится в снимке от
// ведущего.
func (n *Node) Status(status p.PlayerStatus) error {
	if n.Phase != "active" || !validStatus(status) {
		return errors.New("Смена статуса сейчас недоступна")
	}
	if n.engine != nil {
		order := n.State.GetStateOrder()
		if err := n.engine.Status(n.ID, status); err != nil {
			return n.finishErr(err)
		}
		if order != n.engine.State.GetStateOrder() {
			n.broadcast()
		}
		return nil
	}
	m := n.packet(n.peers[n.Master].id)
	if m == nil {
		return errors.New(n.Notice)
	}
	m.Type = &p.GameMessage_PlayerStatusChange{PlayerStatusChange: &p.GameMessage_PlayerStatusChangeMsg{Status: status.Enum()}}
	if len(n.peers[n.Master].waiting) > 0 || !n.track(n.Master, m) {
		return errors.New("Очередь команд заполнена")
	}
	return nil
}

// DeathNote переводит игрока с указанным ником в наблюдатели и рассылает результат. Действие
// доступно ведущему.
func (n *Node) DeathNote(name string) error {
	if n.engine == nil || n.Phase != "active" {
		return errors.New("Тетрадь доступна только ведущему активной игры")
	}
	var target *p.GamePlayer
	for _, pl := range n.State.GetPlayers().GetPlayers() {
		if pl.GetName() != name || pl.GetStatus() != p.PlayerStatus_PLAYING {
			continue
		}
		if target != nil {
			return errors.New("На поле несколько игроков с таким ником")
		}
		target = pl
	}
	if target == nil {
		return errors.New("На поле нет живой змейки с таким ником")
	}
	if err := n.engine.Status(target.GetId(), p.PlayerStatus_VIEWING); err != nil {
		return n.finishErr(err)
	}
	n.broadcast()
	return nil
}

// Leave начинает выход: клиент отправляет Leave, а ведущий с заместителем сначала передаёт ему
// последний снимок.
func (n *Node) Leave() error {
	if n.Phase == "leaving" {
		return nil
	}
	if n.Phase == "" || n.ID == 0 {
		n.Abort("")
		return nil
	}

	if n.engine != nil {
		d := rolePlayer(n.State, p.NodeRole_DEPUTY)
		if d == nil {
			n.Abort("")
			return nil
		}
		seq := n.sendState(endpoint(d), d.GetId())
		if seq < 0 {
			return errors.New("Не удалось отправить последний снимок заместителю")
		}
		n.transferSeq = seq
		n.Phase = "leaving"
		n.deadline = n.now().Add(timeout)
		return nil
	}
	m := n.packet(n.peers[n.Master].id)
	if m == nil {
		return errors.New(n.Notice)
	}
	m.Type = &p.GameMessage_Leave{Leave: &p.GameMessage_LeaveMsg{}}
	if len(n.peers[n.Master].waiting) > 0 || !n.track(n.Master, m) {
		return errors.New("Не удалось отправить запрос на выход")
	}
	n.Phase = "leaving"
	n.deadline = n.now().Add(timeout)
	return nil
}

// Tick проверяет сроки подключения, повторов и потери связи. У ведущего отдельно запускает
// игровой ход по расписанию.
func (n *Node) Tick() {
	now := n.now()
	switch n.Phase {
	case "":
		return
	case "recovering":
		if !now.Before(n.deadline) {
			n.Abort("Не найден новый ведущий игры")
		}
		return
	case "joining":
		if !now.Before(n.deadline) {
			if n.ID == 0 {
				clear(n.peers[n.Master].pending)
				n.provisionalID = 0
				n.buffered = nil
				n.Phase = "recovering"
				n.deadline = now.Add(3 * time.Second)
			} else {
				n.Abort("Не получена конфигурация игры")
			}
			return
		}
		if n.ID > 0 && n.Config == nil && !now.Before(n.nextDiscover) {
			m := n.Envelope()
			if m == nil {
				return
			}
			m.Type = &p.GameMessage_Discover{Discover: &p.GameMessage_DiscoverMsg{}}
			n.write(n.Master, m)
			n.nextDiscover = now.Add(500 * time.Millisecond)
		}
	case "leaving":
		if !now.Before(n.deadline) {
			n.Abort("")
			return
		}
	}
	for a, s := range n.peers {
		if s.id > 0 && now.Sub(s.seen) >= timeout {
			if n.Phase == "leaving" {
				continue
			}
			if n.engine == nil {
				n.loss()
				return
			}
			n.remove(a, s)
			if n.Phase == "" {
				return
			}
			continue
		}
		for seq, q := range s.pending {
			if !q.expires.IsZero() && !now.Before(q.expires) {
				delete(s.pending, seq)
				continue
			}
			if now.Sub(q.sent) >= retry {
				q.sent = now
				n.write(a, q.msg)
				if n.Phase == "" {
					return
				}
			}
		}
		n.flush(a, s)
		if n.Phase == "" {
			return
		}
		if s.id != 0 && now.Sub(s.sent) >= retry {
			hasPing := false
			for _, q := range s.pending {
				if q.msg.GetPing() != nil {
					hasPing = true
					break
				}
			}
			if !hasPing {
				n.ping(a, s)
				if n.Phase == "" {
					return
				}
			}
		}
	}
	if n.engine != nil && n.Phase == "active" && !now.Before(n.nextMove) {
		if err := n.engine.Tick(); err != nil {
			n.Abort(err.Error())
			return
		}
		n.nextMove = n.nextMove.Add(n.interval())
		if !n.nextMove.After(now) {
			n.nextMove = now.Add(n.interval())
		}
		n.broadcast()
	}
}

// ping отправляет соседу запрос подтверждения связи в период без другого исходящего трафика.
func (n *Node) ping(addr netip.AddrPort, s *peer) {
	m := n.packet(s.id)
	if m == nil {
		return
	}
	m.Type = &p.GameMessage_Ping{Ping: &p.GameMessage_PingMsg{}}
	n.track(addr, m)
}
