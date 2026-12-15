package game

import (
	"math"
	"slices"

	p "lab4/protocol"
)

// score прибавляет очко до предельного значения int32.
func score(player *p.GamePlayer) {
	if player.GetScore() < math.MaxInt32 {
		(*player.Score)++
	}
}

// Tick сначала двигает все тела по одному состоянию поля, затем проверяет столкновения, удаляет
// погибших и пополняет еду.
func (g *Game) Tick() error {
	if g.State.GetStateOrder() == math.MaxInt32 {
		return ErrOrder
	}
	food := make(map[Cell]bool, len(g.State.Foods))
	eaten := make(map[Cell]bool)
	for _, f := range g.State.Foods {
		food[cell(f)] = true
	}

	// Все змейки двигаются по одной карте еды, зафиксированной в начале хода.
	bodies := make([][]Cell, len(g.State.Snakes))
	for i, snake := range g.State.Snakes {
		body, _ := Cells(snake, g.Config)
		dir := snake.GetHeadDirection()
		if d, ok := g.turns[snake.GetPlayerId()]; ok {
			dir = d
		}
		head := body[0].move(step[dir], g.Config)
		if food[head] {
			score(g.Player(snake.GetPlayerId()))
			eaten[head] = true
		}
		if !food[head] || len(body) == 32 {
			body = body[:len(body)-1]
		}
		bodies[i] = append([]Cell{head}, body...)
		snake.HeadDirection = dir.Enum()
	}
	clear(g.turns)
	g.State.Foods = slices.DeleteFunc(g.State.Foods, func(f *p.GameState_Coord) bool { return eaten[cell(f)] })

	// До конца проверки столкновений тела всех змеек остаются препятствиями, даже если змейка уже погибла.
	survivors := make([]*p.GameState_Snake, 0, len(bodies))
	for i, body := range bodies {
		snake := g.State.Snakes[i]
		dead := slices.Contains(body[1:], body[0])
		for j, other := range bodies {
			if i != j && slices.Contains(other, body[0]) {
				score(g.Player(g.State.Snakes[j].GetPlayerId()))
				dead = true
			}
		}
		if dead {
			g.Player(snake.GetPlayerId()).Status = p.PlayerStatus_VIEWING.Enum()
		} else {
			snake.Points = encode(body)
			survivors = append(survivors, snake)
		}
	}
	g.State.Snakes = survivors
	g.refill()
	(*g.State.StateOrder)++
	return nil
}
