// Package session управляет ролью и обменом одного участника. Вызывающий код
// сериализует команды интерфейса, обработку датаграмм и вызовы Tick.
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
	waiting         []*p.GameMessage
	roleUpdate      *p.GameMessage
	renewStatus     *p.GameMessage_PlayerStatusChangeMsg
	renewJoin       bool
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
	lastStatusSeq                    int64
}

// New создаёт узел вне игры и подключает функции транспорта для отправки пакетов и определения
// локального адреса.
func New(send func(netip.AddrPort, *p.GameMessage), local func(netip.AddrPort) netip.AddrPort) *Node {
	return &Node{send: send, local: local, now: time.Now, peers: make(map[netip.AddrPort]*peer), roleOrder: -1, lastStatusSeq: -1}
}

// Abort сбрасывает сессию и сохраняет причину для интерфейса. Счётчик исходящих сообщений
// продолжает отсчёт.
func (n *Node) Abort(reason string) {
	now, seq := n.now, n.seq
	*n = *New(n.send, n.local)
	n.now, n.seq, n.Notice = now, seq, reason
}

// Envelope создаёт оболочку протокола v2 со следующим msg_seq; при исчерпании номеров завершает
// сессию.
func (n *Node) Envelope() *p.GameMessage {
	if n.seq == math.MaxInt64 {
		n.Abort("Исчерпаны номера сообщений")
		return nil
	}
	m := &p.GameMessage{ProtocolVersion: proto.Uint32(2), MsgSeq: proto.Int64(n.seq)}
	n.seq++
	return m
}

// validName проверяет непустое имя с учётом ограничения в байтах UTF-8.
func validName(s string, limit int) bool { return len(s) > 0 && len(s) <= limit && utf8.ValidString(s) }

// validStatus проверяет, допустим ли запрошенный игровой статус.
func validStatus(s p.PlayerStatus) bool {
	return s == p.PlayerStatus_PLAYING || s == p.PlayerStatus_VIEWING
}

// validEndpoint проверяет, подходит ли IPv4-адрес с портом для прямой отправки одному узлу.
func validEndpoint(a netip.AddrPort) bool {
	return a.Addr().Is4() && !a.Addr().IsMulticast() && !a.Addr().IsUnspecified() && a.Port() != 0
}

// start проверяет имена и подготавливает узел к новой игре, если нет действующей сессии.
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

// Create создаёт игру и первую змейку, назначает себя ведущим и планирует первый ход.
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

// Join начинает подключение: отправляет запрос ведущему и ставит его в очередь повторов до
// ответа.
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
	if !n.track(addr, m) {
		n.Abort("Не удалось отправить запрос на вход")
		return errors.New(n.Notice)
	}
	return nil
}

// interval переводит длительность хода из конфигурации игры в time.Duration.
func (n *Node) interval() time.Duration {
	return time.Duration(n.Config.GetStateDelayMs()) * time.Millisecond
}

// Seen берёт конфигурацию из объявления выбранной игры. При восстановлении Join может
// перенаправить запрос новому ведущему.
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
		if !n.track(from, n.join) {
			n.Abort("Не удалось повторить вход")
			return
		}
	}
	if n.Phase == "joining" && from == n.Master {
		if n.Config == nil {
			n.Config = a.Config
		}
		n.activate()
	}
}

// activate завершает вступление после получения ID и конфигурации, затем проверяет сохранённый
// ранний снимок.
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

// Advert формирует объявление ведущего со списком участников и признаком возможности входа
// игроком.
func (n *Node) Advert() *p.GameAnnouncement {
	if n.engine == nil || n.Phase != "active" {
		return nil
	}
	return &p.GameAnnouncement{Players: n.State.Players, Config: n.Config, CanJoin: proto.Bool(n.engine.CanJoin()), GameName: proto.String(n.Name)}
}

// alloc находит запись соседа или выделяет новую в пределах бюджета адресов.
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

// packet дополняет оболочку именем игры и известными ID отправителя и адресата.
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

// write проверяет размер сообщения, отмечает время отправки соседу и передаёт пакет транспорту.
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

// track сохраняет исходящее сообщение для повторов и сразу отправляет его. Свежие State и Steer
// вытесняют устаревшие сообщения того же типа.
func (n *Node) track(addr netip.AddrPort, m *p.GameMessage) bool {
	s := n.alloc(addr)
	if s == nil {
		return false
	}
	// Окно сдвигается только после отправки нового сообщения этому соседу.
	var closeSession, refreshState bool
	for seq, q := range s.pending {
		old := q.msg
		if m.GetMsgSeq()-seq >= windowSize {
			switch {
			case old.GetJoin() != nil:
				s.renewJoin = true
			case old.GetPlayerStatusChange() != nil && seq == n.lastStatusSeq:
				s.renewStatus = old.GetPlayerStatusChange()
			case old.GetLeave() != nil || n.Phase == "leaving" && n.engine != nil && seq == n.transferSeq:
				closeSession = true
			case old.GetNodeRoleChange() != nil:
				refreshState = true
			}
			delete(s.pending, seq)
		} else if m.GetState() != nil && old.GetState() != nil || m.GetSteer() != nil && old.GetSteer() != nil {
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
	if m.GetPlayerStatusChange() != nil && m.GetMsgSeq() > n.lastStatusSeq {
		n.lastStatusSeq = m.GetMsgSeq()
		s.renewStatus = nil
	}
	n.write(addr, m)
	if closeSession {
		n.Abort("")
		return false
	}
	if n.Phase == "" {
		return false
	}
	if s.renewJoin || s.renewStatus != nil {
		n.reconcile(addr, s)
	}
	if refreshState && n.engine != nil && n.Phase == "active" && m.GetState() == nil {
		n.sendState(addr, s.id)
	}
	return true
}

// reconcile уточняет исход операции новым запросом, сохраняя исходный срок подключения.
func (n *Node) reconcile(addr netip.AddrPort, s *peer) {
	if len(s.pending) >= queueLimit || len(s.waiting) > 0 || addr != n.Master {
		return
	}
	if s.renewJoin && n.Phase == "joining" && n.ID == 0 {
		next := n.packet(0)
		if next == nil {
			return
		}
		next.Type = n.join.Type
		s.renewJoin = false
		n.join = next
		if !n.track(addr, next) && n.Phase != "" {
			n.Abort("Не удалось уточнить результат входа")
		}
	}
	if change := s.renewStatus; change != nil && n.Phase == "active" {
		s.renewStatus = nil
		own := player(n.State, n.ID)
		if own == nil || own.GetStatus() != change.GetStatus() {
			if err := n.Status(change.GetStatus()); err != nil {
				n.Notice = err.Error()
			}
		}
	}
}

// endpoint извлекает UDP-адрес игрока из снимка для прямой связи после смены ведущего.
func endpoint(player *p.GamePlayer) netip.AddrPort {
	ip, err := netip.ParseAddr(player.GetIpAddress())
	if err != nil {
		return netip.AddrPort{}
	}
	return netip.AddrPortFrom(ip, uint16(player.GetPort()))
}

// player находит участника в снимке по ID или возвращает nil.
func player(st *p.GameState, id int32) *p.GamePlayer {
	for _, pl := range st.GetPlayers().GetPlayers() {
		if pl.GetId() == id {
			return pl
		}
	}
	return nil
}

// rolePlayer находит в снимке участника с указанной сетевой ролью.
func rolePlayer(st *p.GameState, role p.NodeRole) *p.GamePlayer {
	for _, pl := range st.GetPlayers().GetPlayers() {
		if pl.GetRole() == role {
			return pl
		}
	}
	return nil
}

// apply принимает только более свежий снимок и сверяет его версию перед обновлением собственной
// роли.
func (n *Node) apply(st *p.GameState) {
	if st.GetStateOrder() < n.roleOrder || n.State != nil && st.GetStateOrder() <= n.State.GetStateOrder() {
		return
	}
	n.State = st
	n.role = player(st, n.ID).GetRole()
	n.roleOrder = st.GetStateOrder()
}

// finishErr завершает игру при исчерпании номеров состояний и возвращает ошибку вызывающему
// коду.
func (n *Node) finishErr(err error) error {
	if errors.Is(err, game.ErrOrder) {
		n.Abort(err.Error())
	}
	return err
}
