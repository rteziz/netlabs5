package game

import (
	"errors"
	"math"
	"slices"

	"google.golang.org/protobuf/proto"
	p "lab4/protocol"
)

// The session owns Game and serializes all mutations on its event loop.
type Game struct {
	Config    *p.GameConfig
	State     *p.GameState
	turns     map[int32]p.Direction
	lastSteer map[int32]int64
}

var ErrOrder = errors.New("исчерпаны номера состояний игры")

func New(c *p.GameConfig) (*Game, error) {
	if err := ValidateConfig(c); err != nil {
		return nil, err
	}
	return &Game{
		Config: &p.GameConfig{
			Width: proto.Int32(c.GetWidth()), Height: proto.Int32(c.GetHeight()),
			FoodStatic: proto.Int32(c.GetFoodStatic()), StateDelayMs: proto.Int32(c.GetStateDelayMs()),
		},
		State: &p.GameState{
			StateOrder: proto.Int32(0), NextPlayerId: proto.Int32(1), Players: new(p.GamePlayers),
		},
		turns:     make(map[int32]p.Direction),
		lastSteer: make(map[int32]int64),
	}, nil
}

func Restore(c *p.GameConfig, s *p.GameState) (*Game, error) {
	if err := ValidateState(c, s); err != nil {
		return nil, err
	}
	g, err := New(c)
	if err != nil {
		return nil, err
	}
	// Keep a private copy stripped of unknown fields even when we become MASTER.
	buf, err := proto.Marshal(s)
	if err != nil {
		return nil, err
	}
	if err = (proto.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(buf, g.State); err != nil {
		return nil, err
	}
	// Peers may explicitly encode default coordinates or split straight runs.
	// Emit the compact representation from our own endpoint after a handoff.
	for _, snake := range g.State.Snakes {
		body, _ := Cells(snake, g.Config)
		snake.Points = encode(body)
	}
	for i, f := range g.State.Foods {
		g.State.Foods[i] = coord(cell(f))
	}
	return g, nil
}

func (g *Game) Player(id int32) *p.GamePlayer {
	for _, v := range g.State.Players.Players {
		if v.GetId() == id {
			return v
		}
	}
	return nil
}

// CanSpawn accounts for field space and the snake limit when a viewer returns.
func CanSpawn(c *p.GameConfig, s *p.GameState) bool {
	if s == nil || ValidateConfig(c) != nil {
		return false
	}
	g := Game{Config: c, State: s}
	return g.spawn(0) != nil
}

func (g *Game) CanJoin() bool {
	return len(g.State.Players.Players) < 6 && g.State.GetNextPlayerId() < math.MaxInt32 && g.spawn(g.State.GetNextPlayerId()) != nil
}

func (g *Game) Add(name string, kind p.PlayerType, status p.PlayerStatus, ip string, port int32) (int32, error) {
	if !validName(name) {
		return 0, errors.New("имя должно занимать от 1 до 24 байт UTF-8")
	}
	if !validType(kind) || !validStatus(status) {
		return 0, errors.New("неизвестный тип или статус игрока")
	}
	count := len(g.State.Players.Players)
	if count > 0 {
		if _, ok := endpoint(ip, port); !ok {
			return 0, errors.New("неверный IPv4-адрес или порт участника")
		}
		for _, v := range g.State.Players.Players {
			if ip == v.GetIpAddress() && port == v.GetPort() {
				return v.GetId(), nil
			}
		}
	}
	id := g.State.GetNextPlayerId()
	if count >= 6 || id == math.MaxInt32 {
		return 0, errors.New("нет места для нового участника")
	}
	if g.State.GetStateOrder() == math.MaxInt32 {
		return 0, ErrOrder
	}
	player := &p.GamePlayer{Name: proto.String(name), Id: proto.Int32(id), Status: status.Enum(), Type: kind.Enum(), Score: proto.Int32(0), Role: p.NodeRole_NORMAL.Enum()}
	switch count {
	case 0:
		player.Role = p.NodeRole_MASTER.Enum()
	case 1:
		player.Role = p.NodeRole_DEPUTY.Enum()
	}
	if count > 0 {
		player.IpAddress, player.Port = proto.String(ip), proto.Int32(port)
	}
	if status == p.PlayerStatus_PLAYING {
		snake := g.spawn(id)
		if snake == nil {
			return 0, errors.New("нет места для змейки")
		}
		g.State.Snakes = append(g.State.Snakes, snake)
	}
	g.State.Players.Players = append(g.State.Players.Players, player)
	*g.State.NextPlayerId = id + 1
	(*g.State.StateOrder)++
	g.refill()
	return id, nil
}

func (g *Game) removeSnake(id int32) {
	g.State.Snakes = slices.DeleteFunc(g.State.Snakes, func(s *p.GameState_Snake) bool { return s.GetPlayerId() == id })
	delete(g.turns, id)
}

func (g *Game) Remove(id int32) error {
	player := g.Player(id)
	if player == nil {
		return errors.New("участник уже вышел")
	}
	if g.State.GetStateOrder() == math.MaxInt32 {
		return ErrOrder
	}
	g.removeSnake(id)
	delete(g.lastSteer, id)
	players := slices.DeleteFunc(g.State.Players.Players, func(v *p.GamePlayer) bool { return v.GetId() == id })
	g.State.Players.Players = players
	if player.GetRole() == p.NodeRole_MASTER {
		for _, v := range players {
			if v.GetRole() == p.NodeRole_DEPUTY {
				v.Role = p.NodeRole_MASTER.Enum()
				v.IpAddress, v.Port = nil, nil
				break
			}
		}
	}
	if player.GetRole() != p.NodeRole_NORMAL {
		for _, v := range players {
			if v.GetRole() == p.NodeRole_NORMAL {
				v.Role = p.NodeRole_DEPUTY.Enum()
				break
			}
		}
	}
	(*g.State.StateOrder)++
	g.refill()
	return nil
}

func (g *Game) Status(id int32, status p.PlayerStatus) error {
	player := g.Player(id)
	if player == nil || !validStatus(status) {
		return errors.New("неверный участник или статус")
	}
	if player.GetStatus() == status {
		return nil
	}
	if g.State.GetStateOrder() == math.MaxInt32 {
		return ErrOrder
	}
	if status == p.PlayerStatus_PLAYING {
		snake := g.spawn(id)
		if snake == nil {
			return errors.New("нет места для змейки")
		}
		g.State.Snakes = append(g.State.Snakes, snake)
	} else {
		g.removeSnake(id)
	}
	player.Status = status.Enum()
	(*g.State.StateOrder)++
	g.refill()
	return nil
}

func (g *Game) Steer(id int32, d p.Direction, seq int64) bool {
	if last, seen := g.lastSteer[id]; seq < 0 || (seen && seq <= last) || !validDirection(d) {
		return false
	}
	for _, snake := range g.State.Snakes {
		if snake.GetPlayerId() != id {
			continue
		}
		body, _ := Cells(snake, g.Config)
		if body[0].move(step[d], g.Config) == body[1] {
			return false
		}
		g.lastSteer[id] = seq
		g.turns[id] = d
		return true
	}
	return false
}
