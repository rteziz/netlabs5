// Package session implements one participant in a Snakes v2 game. The caller
// serializes UI commands, incoming datagrams and Tick on the same node.
package session

import (
	"errors"
	"math"
	"net/netip"
	"time"
	"unicode/utf8"

	"lab4/game"
	p "lab4/protocol"

	"google.golang.org/protobuf/proto"
)

const retry = 100 * time.Millisecond
const timeout = time.Second
const endpointBudget = 64
const queueLimit = 64
const windowSize = 1024

type pending struct {
	msg           *p.GameMessage
	sent, expires time.Time
}
type receipt struct {
	sender, receiver int32
	kind             int
	response         *p.GameMessage
}
type peer struct {
	id              int32
	seen, sent      time.Time
	high, statusSeq int64
	replies         map[int64]receipt
	pending         map[int64]*pending
}
type Node struct {
	Name, Phase, Notice string
	ID                  int32
	Master              netip.AddrPort
	Config              *p.GameConfig
	State               *p.GameState

	send                             func(netip.AddrPort, *p.GameMessage)
	local                            func(netip.AddrPort) netip.AddrPort
	now                              func() time.Time
	engine                           *game.Game
	peers                            map[netip.AddrPort]*peer
	seq                              int64
	deadline, nextMove, nextDiscover time.Time
	join                             *p.GameMessage
	buffered                         *p.GameState
	provisionalID                    int32
	role                             p.NodeRole
	roleOrder                        int32
	transferSeq                      int64
}

func New(send func(netip.AddrPort, *p.GameMessage), local func(netip.AddrPort) netip.AddrPort) *Node {
	return &Node{send: send, local: local, now: time.Now, peers: make(map[netip.AddrPort]*peer), roleOrder: -1}
}
func (n *Node) Abort(reason string) {
	now, seq := n.now, n.seq
	*n = *New(n.send, n.local)
	n.now, n.seq, n.Notice = now, seq, reason
}
func (n *Node) Envelope() *p.GameMessage {
	if n.seq == math.MaxInt64 {
		n.Abort("Исчерпаны номера сообщений")
		return nil
	}
	m := &p.GameMessage{ProtocolVersion: proto.Uint32(2), MsgSeq: proto.Int64(n.seq)}
	n.seq++
	return m
}
func validName(s string, limit int) bool { return len(s) > 0 && len(s) <= limit && utf8.ValidString(s) }
func validStatus(s p.PlayerStatus) bool {
	return s == p.PlayerStatus_PLAYING || s == p.PlayerStatus_VIEWING
}
func validEndpoint(a netip.AddrPort) bool {
	return a.Addr().Is4() && !a.Addr().IsMulticast() && !a.Addr().IsUnspecified() && a.Port() != 0
}
func (n *Node) start(name, player string) error {
	if n.Phase != "" {
		return errors.New("Сначала выйдите из текущей игры")
	}
	if !validName(name, 32) || !validName(player, 24) {
		return errors.New("Проверьте имена игры (до 32 байт) и игрока (до 24 байт)")
	}
	n.Abort("")
	n.Name = name
	return nil
}
func (n *Node) Create(name, player string, c *p.GameConfig) error {
	g, err := game.New(c)
	if err != nil {
		return err
	}
	id, err := g.Add(player, p.PlayerType_HUMAN, p.PlayerStatus_PLAYING, "", 0)
	if err != nil {
		return err
	}
	if err = n.start(name, player); err != nil {
		return err
	}
	n.Phase, n.ID, n.role, n.Config, n.engine, n.State = "active", id, p.NodeRole_MASTER, g.Config, g, g.State
	n.nextMove = n.now().Add(n.interval())
	return nil
}
func (n *Node) Join(addr netip.AddrPort, name, player string, status p.PlayerStatus, c *p.GameConfig) error {
	if !validEndpoint(addr) || !validStatus(status) {
		return errors.New("Некорректный адрес или статус игрока")
	}
	if c != nil {
		if err := game.ValidateConfig(c); err != nil {
			return err
		}
	}
	if err := n.start(name, player); err != nil {
		return err
	}
	m := n.Envelope()
	if m == nil {
		return errors.New(n.Notice)
	}
	m.GameName = proto.String(name)
	m.Type = &p.GameMessage_Join{Join: &p.GameMessage_JoinMsg{GameName: proto.String(name), PlayerName: proto.String(player), RequestedStatus: status.Enum()}}
	n.Phase, n.Master, n.Config, n.join = "joining", addr, c, m
	n.deadline = n.now().Add(5 * time.Second)
	n.track(addr, m)
	return nil
}
func (n *Node) interval() time.Duration {
	return time.Duration(n.Config.GetStateDelayMs()) * time.Millisecond
}
func (n *Node) Seen(from netip.AddrPort, a *p.GameAnnouncement) {
	if n.Name != a.GetGameName() || game.ValidateConfig(a.GetConfig()) != nil {
		return
	}
	if n.Phase == "recovering" && from != n.Master && validEndpoint(from) {
		n.Master = from
		n.Phase = "joining"
		n.deadline = n.now().Add(5 * time.Second)
		n.Config = a.Config
		n.join.ReceiverId = nil
		n.track(from, n.join)
	}
	if n.Phase == "joining" && from == n.Master {
		if n.Config == nil {
			n.Config = a.Config
		}
		n.activate()
	}
}
func (n *Node) activate() {
	if n.Phase != "joining" || n.ID == 0 || n.Config == nil {
		return
	}
	n.Phase = "active"
	if n.buffered != nil {
		if game.ValidateState(n.Config, n.buffered) == nil {
			n.apply(n.buffered)
		}
		n.buffered = nil
	}
}
func (n *Node) Advert() *p.GameAnnouncement {
	if n.engine == nil || n.Phase != "active" {
		return nil
	}
	return &p.GameAnnouncement{Players: n.State.Players, Config: n.Config, CanJoin: proto.Bool(n.engine.CanJoin()), GameName: proto.String(n.Name)}
}
func (n *Node) alloc(addr netip.AddrPort) *peer {
	if s := n.peers[addr]; s != nil {
		return s
	}
	if len(n.peers) >= endpointBudget {
		return nil
	}
	s := &peer{high: -1, statusSeq: -1, replies: make(map[int64]receipt), pending: make(map[int64]*pending)}
	n.peers[addr] = s
	return s
}
func (n *Node) packet(to int32) *p.GameMessage {
	m := n.Envelope()
	if m == nil {
		return nil
	}
	m.GameName = proto.String(n.Name)
	if n.ID > 0 {
		m.SenderId = proto.Int32(n.ID)
	}
	if to > 0 {
		m.ReceiverId = proto.Int32(to)
	}
	return m
}
func (n *Node) write(addr netip.AddrPort, m *p.GameMessage) {
	if proto.Size(m) > 1200 {
		n.Abort("Исходящее сообщение превышает 1200 байт")
		return
	}
	if s := n.peers[addr]; s != nil {
		s.sent = n.now()
	}
	n.send(addr, m)
}
func (n *Node) track(addr netip.AddrPort, m *p.GameMessage) bool {
	s := n.alloc(addr)
	if s == nil {
		return false
	}
	for seq, q := range s.pending {
		if m.GetMsgSeq()-seq >= windowSize || m.GetState() != nil && q.msg.GetState() != nil || m.GetSteer() != nil && q.msg.GetSteer() != nil {
			delete(s.pending, seq)
		}
	}
	if len(s.pending) >= queueLimit {
		return false
	}
	q := &pending{msg: m, sent: n.now()}
	if s.id == 0 && m.GetError() != nil {
		q.expires = q.sent.Add(timeout)
	}
	s.pending[m.GetMsgSeq()] = q
	n.write(addr, m)
	return true
}
func endpoint(player *p.GamePlayer) netip.AddrPort {
	ip, err := netip.ParseAddr(player.GetIpAddress())
	if err != nil {
		return netip.AddrPort{}
	}
	return netip.AddrPortFrom(ip, uint16(player.GetPort()))
}
func player(st *p.GameState, id int32) *p.GamePlayer {
	for _, pl := range st.GetPlayers().GetPlayers() {
		if pl.GetId() == id {
			return pl
		}
	}
	return nil
}
func rolePlayer(st *p.GameState, role p.NodeRole) *p.GamePlayer {
	for _, pl := range st.GetPlayers().GetPlayers() {
		if pl.GetRole() == role {
			return pl
		}
	}
	return nil
}
func (n *Node) apply(st *p.GameState) {
	if n.State != nil && st.GetStateOrder() <= n.State.GetStateOrder() {
		return
	}
	n.State = st
	if st.GetStateOrder() >= n.roleOrder {
		n.role = player(st, n.ID).GetRole()
		n.roleOrder = st.GetStateOrder()
	}
}
func (n *Node) finishErr(err error) error {
	if errors.Is(err, game.ErrOrder) {
		n.Abort(err.Error())
	}
	return err
}
