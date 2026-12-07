package session

import (
	"net/netip"

	"google.golang.org/protobuf/proto"
	"lab4/game"
	p "lab4/protocol"
)

func (n *Node) sendState(addr netip.AddrPort, id int32) int64 {
	m := n.packet(id)
	if m == nil {
		return -1
	}
	// The engine advances in place. Freeze this exact snapshot for retransmits.
	m.Type = &p.GameMessage_State{State: &p.GameMessage_StateMsg{State: proto.Clone(n.engine.State).(*p.GameState)}}
	if !n.track(addr, m) {
		return -1
	}
	return m.GetMsgSeq()
}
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
		n.track(a, m)
	}
	n.broadcast()
}
func (n *Node) remove(from netip.AddrPort, s *peer) {
	oldDeputy := rolePlayer(n.State, p.NodeRole_DEPUTY).GetId()
	if err := n.engine.Remove(s.id); err != nil {
		n.Abort(err.Error())
		return
	}
	s.id = 0
	clear(s.pending)
	n.publish(oldDeputy, false)
}

// Promote from the last complete snapshot. The previous master disappears;
// the engine chooses a new deputy and preserves the next player ID.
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
	// In-flight local commands are now delivered directly to the new master.
	var latestStatus, latestSteer *p.GameMessage
	if oldPeer != nil {
		for _, q := range oldPeer.pending {
			m := q.msg
			if m.GetPlayerStatusChange() != nil && (latestStatus == nil || m.GetMsgSeq() > latestStatus.GetMsgSeq()) {
				latestStatus = m
			}
			if m.GetSteer() != nil && (latestSteer == nil || m.GetMsgSeq() > latestSteer.GetMsgSeq()) {
				latestSteer = m
			}
		}
		oldPeer.id = 0
		clear(oldPeer.pending)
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
	if latestStatus != nil {
		if err := n.Status(latestStatus.GetPlayerStatusChange().GetStatus()); err != nil {
			n.Notice = err.Error()
		}
	}
	if latestSteer != nil && n.engine != nil {
		n.engine.Steer(n.ID, latestSteer.GetSteer().GetDirection(), latestSteer.GetMsgSeq())
	}
}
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
	old.id = 0
	for seq, q := range old.pending {
		delete(old.pending, seq)
		m := q.msg
		if m.GetPing() != nil {
			continue
		}
		m.ReceiverId = proto.Int32(s.id)
		n.track(addr, m)
	}
}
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
