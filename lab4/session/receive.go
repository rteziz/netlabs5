package session

import (
	"math"
	"net/netip"
	"unicode/utf8"

	"lab4/game"
	p "lab4/protocol"

	"google.golang.org/protobuf/proto"
)

// Handle проверяет входящее сообщение и полномочия отправителя. ACK сопоставляется с исходящим
// запросом, а на повтор запроса возвращается сохранённый ответ.
func (n *Node) Handle(from netip.AddrPort, m *p.GameMessage) {
	if n.Phase == "" || n.Phase == "recovering" || m.GetProtocolVersion() != 2 || m.GetMsgSeq() < 0 || m.GetGameName() != n.Name {
		return
	}
	s := n.peers[from]
	if m.GetAck() != nil {
		if s != nil {
			n.handleAck(from, s, m)
		}
		return
	}
	seq := m.GetMsgSeq()
	if s != nil && (n.engine != nil || from == n.Master) {
		if r, ok := s.replies[seq]; ok {
			if r.sender == m.GetSenderId() && r.receiver == m.GetReceiverId() && r.kind == kind(m) {
				n.write(from, r.response)
				if s.id > 0 && (n.engine != nil || from == n.Master) {
					s.seen = n.now()
				}
			}
			return
		}
		if seq <= s.high-windowSize {
			return
		}
	}
	if n.engine != nil {
		if m.GetJoin() != nil {
			n.acceptJoin(from, m)
			return
		}
		if s == nil || s.id == 0 || m.GetSenderId() != s.id || m.GetReceiverId() != n.ID {
			return
		}
		n.masterRequest(from, s, m)
		return
	}
	if from != n.Master {
		// Заместитель может объявить о смене роли до истечения таймаута прежнего ведущего.
		d := rolePlayer(n.State, p.NodeRole_DEPUTY)
		if d == nil || d.GetId() == n.ID || endpoint(d) != from || m.GetSenderId() != d.GetId() || m.GetReceiverId() != n.ID {
			return
		}
		change := m.GetNodeRoleChange()
		if change == nil || change.SenderRole == nil || change.GetSenderRole() != p.NodeRole_MASTER || change.GetStateOrder() <= n.State.GetStateOrder() || !validChange(change) {
			return
		}
		n.switchMaster(d)
		s = n.peers[from]
	}
	if s == nil || m.GetSenderId() <= 0 || (s.id > 0 && m.GetSenderId() != s.id) {
		return
	}
	if m.GetError() != nil {
		n.clientError(from, s, m)
		return
	}
	if m.GetReceiverId() <= 0 || (n.ID != 0 && m.GetReceiverId() != n.ID) {
		return
	}
	switch {
	case m.GetState() != nil:
		st := m.GetState().GetState()
		if st == nil || st.GetStateOrder() < 0 || game.ValidatePlayers(st.GetPlayers()) != nil {
			return
		}
		master := rolePlayer(st, p.NodeRole_MASTER)
		own := player(st, m.GetReceiverId())
		if master.GetId() != m.GetSenderId() || own == nil || own == master {
			return
		}
		if n.ID == 0 {
			if n.Phase != "joining" || n.join == nil || own.GetName() != n.join.GetJoin().GetPlayerName() {
				return
			}
			// За NAT ведущий видит внешний адрес. Если локальный адрес есть в составе,
			// он должен принадлежать именно получателю этого снимка.
			if n.local != nil {
				local := n.local(from)
				for _, pl := range st.GetPlayers().GetPlayers() {
					if local.IsValid() && endpoint(pl) == local && pl != own {
						return
					}
				}
			}
			if n.buffered != nil && endpoint(player(n.buffered, own.GetId())) != endpoint(own) {
				return
			}
			if n.provisionalID != 0 && n.provisionalID != own.GetId() {
				return
			}
		}
		if n.Config != nil && game.ValidateState(n.Config, st) != nil {
			return
		}
		n.reply(from, s, m, m.GetReceiverId(), m.GetSenderId())
		if n.ID == 0 {
			n.provisionalID = own.GetId()
		}
		if n.ID == 0 || n.Config == nil {
			if n.buffered == nil || st.GetStateOrder() > n.buffered.GetStateOrder() {
				n.buffered = st
			}
		} else {
			n.apply(st)
		}
	case m.GetPing() != nil:
		if n.provisionalID != 0 && n.provisionalID != m.GetReceiverId() {
			return
		}
		n.reply(from, s, m, m.GetReceiverId(), m.GetSenderId())
	case m.GetNodeRoleChange() != nil:
		ch := m.GetNodeRoleChange()
		if n.ID == 0 || !validChange(ch) {
			return
		}
		handoff := ch.GetReceiverRole() == p.NodeRole_MASTER && ch.SenderRole != nil && ch.GetSenderRole() == p.NodeRole_NORMAL
		if ch.GetReceiverRole() == p.NodeRole_MASTER && !handoff {
			return
		}
		order := ch.GetStateOrder()
		stale := (n.State != nil && order <= n.State.GetStateOrder()) || order < n.roleOrder
		if handoff && !stale && (n.role != p.NodeRole_DEPUTY || n.State == nil || int64(order) != int64(n.State.GetStateOrder())+1) {
			return
		}
		n.reply(from, s, m, n.ID, s.id)
		if stale {
			return
		}
		if handoff {
			n.promote()
			return
		}
		if ch.ReceiverRole != nil {
			n.role, n.roleOrder = ch.GetReceiverRole(), order
		}
	}
}

// validChange проверяет сочетание ролей и номер состояния в уведомлении о смене роли.
func validChange(c *p.GameMessage_NodeRoleChangeMsg) bool {
	if c.GetStateOrder() < 0 || c.SenderRole == nil && c.ReceiverRole == nil {
		return false
	}
	for _, r := range []*p.NodeRole{c.SenderRole, c.ReceiverRole} {
		if r != nil && (*r < p.NodeRole_NORMAL || *r > p.NodeRole_DEPUTY) {
			return false
		}
	}
	if c.SenderRole != nil && c.GetSenderRole() != p.NodeRole_MASTER {
		return c.GetSenderRole() == p.NodeRole_NORMAL && c.ReceiverRole != nil && c.GetReceiverRole() == p.NodeRole_MASTER
	}
	return c.ReceiverRole == nil || c.GetReceiverRole() != p.NodeRole_MASTER
}

// kind различает типы запросов при проверке дубликата с уже известным msg_seq.
func kind(m *p.GameMessage) int {
	switch m.Type.(type) {
	case *p.GameMessage_Join:
		return 1
	case *p.GameMessage_Ping:
		return 2
	case *p.GameMessage_State:
		return 3
	case *p.GameMessage_NodeRoleChange:
		return 4
	case *p.GameMessage_Steer:
		return 5
	case *p.GameMessage_Error:
		return 6
	case *p.GameMessage_PlayerStatusChange:
		return 7
	case *p.GameMessage_Leave:
		return 8
	}
	return 0
}

// remember сохраняет ответ на запрос и освобождает записи, выпавшие из окна последних 1024
// номеров.
func (s *peer) remember(req, response *p.GameMessage) {
	seq := req.GetMsgSeq()
	if seq > s.high {
		// Если номера идут подряд, за границу окна выходит только одна запись.
		if s.high >= 0 && seq-s.high < windowSize {
			for old := s.high - windowSize + 1; old <= seq-windowSize; old++ {
				delete(s.replies, old)
			}
		} else {
			clear(s.replies)
		}
		s.high = seq
	}
	s.replies[seq] = receipt{req.GetSenderId(), req.GetReceiverId(), kind(req), response}
}

// reply подтверждает запрос его исходным номером и запоминает ACK для возможного повтора.
func (n *Node) reply(addr netip.AddrPort, s *peer, req *p.GameMessage, fromID, toID int32) {
	ack := &p.GameMessage{MsgSeq: proto.Int64(req.GetMsgSeq()), GameName: proto.String(n.Name), ProtocolVersion: proto.Uint32(2), Type: &p.GameMessage_Ack{Ack: &p.GameMessage_AckMsg{}}}
	if fromID > 0 {
		ack.SenderId = proto.Int32(fromID)
	}
	if toID > 0 {
		ack.ReceiverId = proto.Int32(toID)
	}
	s.remember(req, ack)
	s.seen = n.now()
	n.write(addr, ack)
}

// reject формирует Error со ссылкой на отвергнутый запрос и ожидает ACK самой ошибки.
func (n *Node) reject(addr netip.AddrPort, s *peer, req *p.GameMessage, description string) {
	if len(s.pending) >= queueLimit {
		return
	}
	m := n.packet(req.GetSenderId())
	if m == nil {
		return
	}
	m.Type = &p.GameMessage_Error{Error: &p.GameMessage_ErrorMsg{RequestSeq: proto.Int64(req.GetMsgSeq()), ErrorMessage: proto.String(description)}}
	s.remember(req, m)
	s.seen = n.now()
	n.track(addr, m)
}

// acceptJoin допускает нового участника или возвращает уже выданный ID при повторном входе с
// того же адреса.
func (n *Node) acceptJoin(from netip.AddrPort, m *p.GameMessage) {
	j := m.GetJoin()
	if j.GetGameName() != n.Name || m.SenderId != nil || (m.ReceiverId != nil && m.GetReceiverId() != n.ID) || !validName(j.GetPlayerName(), 24) || !validStatus(j.GetRequestedStatus()) || j.GetPlayerType() != p.PlayerType_HUMAN && j.GetPlayerType() != p.PlayerType_ROBOT {
		return
	}
	s := n.alloc(from)
	if s == nil {
		return
	}
	if s.id != 0 {
		n.reply(from, s, m, n.ID, s.id)
		n.sendState(from, s.id)
		return
	}
	if n.Phase != "active" {
		return
	}
	oldDeputy := rolePlayer(n.State, p.NodeRole_DEPUTY).GetId()
	id, err := n.engine.Add(j.GetPlayerName(), j.GetPlayerType(), j.GetRequestedStatus(), from.Addr().String(), int32(from.Port()))
	if err != nil {
		n.finishErr(err)
		if n.engine != nil {
			n.reject(from, s, m, err.Error())
		}
		return
	}
	s.id = id
	s.statusSeq = -1
	n.reply(from, s, m, n.ID, id)
	n.publish(oldDeputy, false)
}

// masterRequest применяет команды зарегистрированного участника на ведущем и отправляет ответ.
func (n *Node) masterRequest(from netip.AddrPort, s *peer, m *p.GameMessage) {
	switch {
	case m.GetPing() != nil:
		n.reply(from, s, m, n.ID, s.id)
	case m.GetSteer() != nil && n.Phase == "active":
		d := m.GetSteer().GetDirection()
		if d < p.Direction_UP || d > p.Direction_RIGHT {
			return
		}
		if n.engine.Player(s.id).GetStatus() != p.PlayerStatus_PLAYING {
			return
		}
		n.engine.Steer(s.id, d, m.GetMsgSeq())
		n.reply(from, s, m, n.ID, s.id)
	case m.GetPlayerStatusChange() != nil && n.Phase == "active":
		status := m.GetPlayerStatusChange().GetStatus()
		if !validStatus(status) {
			return
		}
		if m.GetMsgSeq() <= s.statusSeq {
			n.reply(from, s, m, n.ID, s.id)
			return
		}
		// Даже после отказа в смене статуса более ранние запросы уже устарели.
		order := n.engine.State.GetStateOrder()
		if len(s.pending) >= queueLimit {
			return
		}
		s.statusSeq = m.GetMsgSeq()
		if err := n.engine.Status(s.id, status); err != nil {
			n.finishErr(err)
			if n.engine != nil {
				n.reject(from, s, m, err.Error())
			}
			return
		}
		n.reply(from, s, m, n.ID, s.id)
		if n.engine.State.GetStateOrder() == order {
			n.sendState(from, s.id)
		} else {
			n.broadcast()
		}
	case m.GetLeave() != nil && n.Phase == "active":
		n.reply(from, s, m, n.ID, s.id)
		n.remove(from, s)
	}
}

// handleAck снимает подтверждённое сообщение с повторов и продолжает операцию, ожидавшую ACK,
// например вступление или передачу роли.
func (n *Node) handleAck(from netip.AddrPort, s *peer, m *p.GameMessage) {
	q := s.pending[m.GetMsgSeq()]
	if q == nil {
		return
	}
	req := q.msg
	if req.GetJoin() != nil {
		if m.GetSenderId() == math.MaxInt32 || m.GetReceiverId() == math.MaxInt32 {
			return
		}
		if n.Phase != "joining" || from != n.Master || m.GetSenderId() <= 0 || m.GetReceiverId() <= 0 || m.GetReceiverId() == m.GetSenderId() || n.provisionalID != 0 && n.provisionalID != m.GetReceiverId() {
			return
		}
		if n.buffered != nil && rolePlayer(n.buffered, p.NodeRole_MASTER).GetId() != m.GetSenderId() {
			return
		}
		n.ID = m.GetReceiverId()
		s.id = m.GetSenderId()
	} else if m.GetSenderId() != req.GetReceiverId() || m.GetReceiverId() != req.GetSenderId() {
		return
	}
	delete(s.pending, m.GetMsgSeq())
	s.seen = n.now()
	if req.GetJoin() != nil {
		n.activate()
		return
	}
	if n.Phase == "leaving" {
		if req.GetLeave() != nil || req.GetNodeRoleChange() != nil && req.GetMsgSeq() == n.transferSeq {
			n.Abort("")
			return
		}
		if n.engine != nil && req.GetState() != nil && m.GetMsgSeq() == n.transferSeq {
			if n.State.GetStateOrder() == math.MaxInt32 {
				n.Abort("Исчерпаны номера состояний")
				return
			}
			ch := n.packet(s.id)
			if ch == nil {
				return
			}
			ch.Type = &p.GameMessage_NodeRoleChange{NodeRoleChange: &p.GameMessage_NodeRoleChangeMsg{StateOrder: proto.Int32(n.State.GetStateOrder() + 1), SenderRole: p.NodeRole_NORMAL.Enum(), ReceiverRole: p.NodeRole_MASTER.Enum()}}
			if !n.track(from, ch) {
				n.Abort("Не удалось передать управление заместителю")
				return
			}
			n.transferSeq = ch.GetMsgSeq()
		}
	}
}

// clientError подтверждает ошибку ведущего и по request_seq находит запрос, которому она
// относится.
func (n *Node) clientError(from netip.AddrPort, s *peer, m *p.GameMessage) {
	e := m.GetError()
	if len(e.GetErrorMessage()) > 128 || !utf8.ValidString(e.GetErrorMessage()) || e.GetRequestSeq() < 0 {
		return
	}
	q := s.pending[e.GetRequestSeq()]
	if n.ID > 0 && m.GetReceiverId() != n.ID {
		return
	}
	if n.ID == 0 && (q == nil || q.msg.GetJoin() == nil || m.ReceiverId != nil) {
		return
	}
	n.reply(from, s, m, n.ID, m.GetSenderId())
	if q == nil {
		return
	}
	if q.msg.GetJoin() != nil {
		n.Abort(e.GetErrorMessage())
		return
	}
	if q.msg.GetPlayerStatusChange() != nil {
		delete(s.pending, e.GetRequestSeq())
		n.Notice = e.GetErrorMessage()
	}
}
