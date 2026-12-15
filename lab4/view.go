package main

import (
	"net"
	"net/netip"
	"sort"
	"time"

	"lab4/game"
	pb "lab4/protocol"
)

type fields = map[string]any

// view собирает данные для браузера: каталог игр, клетки поля, участников и состояние
// подключения.
func (n *network) view() fields {
	node := n.node
	master := node.Master
	if !master.IsValid() && node.Phase != "" && n.socket != nil {
		port := n.socket.LocalAddr().(*net.UDPAddr).AddrPort().Port()
		master = netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), port)
	}
	id := n.catalogID(master, node.Name)
	keys := make([]string, 0, len(n.games))
	for key := range n.games {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	games := make([]fields, 0, len(keys))
	for _, key := range keys {
		g := n.games[key]
		players := g.game.GetPlayers().GetPlayers()
		snakes := 0
		for _, p := range players {
			if p.GetStatus() == pb.PlayerStatus_PLAYING {
				snakes++
			}
		}
		games = append(games, fields{
			"id": key, "name": g.game.GetGameName(), "source": g.source,
			"players": len(players), "snakes": snakes,
			"canPlay": g.game.GetCanJoin(), "canWatch": len(players) < 6,
		})
	}
	v := fields{
		"session": nil, "games": games, "error": node.Notice,
		"lanAvailable": n.multicast != nil, "courseAvailable": time.Since(n.courseSeen) < 3*time.Second,
	}
	switch node.Phase {
	case "active":
		if node.State == nil {
			v["pending"] = "Ожидаем игровое поле…"
		}
	case "joining":
		v["pending"] = "Подключаемся к игре…"
	case "recovering":
		v["pending"] = "Ищем нового ведущего…"
	case "leaving":
		v["pending"] = "Выходим из игры…"
	}
	if node.State == nil || node.Config == nil {
		return v
	}
	c, s := node.Config, node.State
	players := make([]fields, 0, len(s.GetPlayers().GetPlayers()))
	for _, p := range s.GetPlayers().GetPlayers() {
		players = append(players, fields{
			"id": p.GetId(), "name": p.GetName(), "score": p.GetScore(),
			"role": p.GetRole().String(), "status": p.GetStatus().String(),
		})
	}
	snakes := make([]fields, 0, len(s.Snakes))
	for _, snake := range s.Snakes {
		cells, err := game.Cells(snake, c)
		if err != nil {
			continue
		}
		body := make([]fields, 0, len(cells))
		for _, cell := range cells {
			body = append(body, fields{"x": cell.X, "y": cell.Y})
		}
		snakes = append(snakes, fields{"id": snake.GetPlayerId(), "body": body})
	}
	foods := make([]fields, 0, len(s.Foods))
	for _, f := range s.Foods {
		foods = append(foods, fields{"x": f.GetX(), "y": f.GetY()})
	}
	v["session"] = fields{
		"id": id, "name": node.Name, "selfId": node.ID,
		"width": c.GetWidth(), "height": c.GetHeight(),
		"foodStatic": c.GetFoodStatic(), "delay": c.GetStateDelayMs(),
		"players": players, "snakes": snakes, "foods": foods, "canPlay": game.CanSpawn(c, s),
	}
	return v
}
