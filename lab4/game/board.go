// Package game содержит правила движения, размещения змей и проверки состояния поля.
package game

import (
	"errors"
	"math/rand/v2"

	"google.golang.org/protobuf/proto"
	p "lab4/protocol"
)

type Cell struct{ X, Y int32 }

var step = [...]Cell{
	p.Direction_UP: {0, -1}, p.Direction_DOWN: {0, 1},
	p.Direction_LEFT: {-1, 0}, p.Direction_RIGHT: {1, 0},
}

// validDirection проверяет допустимость направления движения головы.
func validDirection(d p.Direction) bool { return d >= p.Direction_UP && d <= p.Direction_RIGHT }

// move смещает клетку и переносит её через противоположный край поля при пересечении границы.
func (a Cell) move(d Cell, c *p.GameConfig) Cell {
	w, h := c.GetWidth(), c.GetHeight()
	return Cell{(a.X + d.X + w) % w, (a.Y + d.Y + h) % h}
}

// onBoard проверяет, лежит ли абсолютная координата внутри поля.
func (a Cell) onBoard(c *p.GameConfig) bool {
	return a.X >= 0 && a.X < c.GetWidth() && a.Y >= 0 && a.Y < c.GetHeight()
}

// cell читает координаты protobuf-точки во внутренний тип Cell.
func cell(v *p.GameState_Coord) Cell { return Cell{v.GetX(), v.GetY()} }

// coord преобразует клетку или смещение в protobuf-точку, опуская нулевые компоненты.
func coord(a Cell) *p.GameState_Coord {
	v := new(p.GameState_Coord)
	if a.X != 0 {
		v.X = proto.Int32(a.X)
	}
	if a.Y != 0 {
		v.Y = proto.Int32(a.Y)
	}
	return v
}

// sign возвращает единичный шаг по оси со знаком смещения или ноль.
func sign(v int32) int32 {
	if v < 0 {
		return -1
	}
	if v > 0 {
		return 1
	}
	return 0
}

// Cells разворачивает сетевые смещения тела в соседние клетки от головы к хвосту с учётом границ
// тора.
func Cells(s *p.GameState_Snake, c *p.GameConfig) ([]Cell, error) {
	if err := ValidateConfig(c); err != nil {
		return nil, err
	}
	if len(s.GetPoints()) < 2 || len(s.GetPoints()) > 32 || s.Points[0] == nil {
		return nil, errors.New("неверная длина змейки")
	}
	at := cell(s.Points[0])
	if !at.onBoard(c) {
		return nil, errors.New("голова вне поля")
	}
	body := []Cell{at}
	for _, v := range s.Points[1:] {
		x, y := v.GetX(), v.GetY()
		if (x == 0) == (y == 0) || x < -31 || x > 31 || y < -31 || y > 31 {
			return nil, errors.New("неверное смещение тела")
		}
		d := Cell{sign(x), sign(y)}
		count := int(x*d.X + y*d.Y)
		if len(body)+count > 32 {
			return nil, errors.New("змейка длиннее 32 клеток")
		}
		for range count {
			at = at.move(d, c)
			body = append(body, at)
		}
	}
	return body, nil
}

// encode сжимает последовательные шаги тела в прямые отрезки для передачи по сети.
func encode(body []Cell) []*p.GameState_Coord {
	points := []*p.GameState_Coord{coord(body[0])}
	var run, previous Cell
	for i := 1; i < len(body); i++ {
		d := Cell{body[i].X - body[i-1].X, body[i].Y - body[i-1].Y}
		if d.X > 1 {
			d.X = -1
		} else if d.X < -1 {
			d.X = 1
		}
		if d.Y > 1 {
			d.Y = -1
		} else if d.Y < -1 {
			d.Y = 1
		}
		if i > 1 && d != previous {
			points = append(points, coord(run))
			run = Cell{}
		}
		run.X += d.X
		run.Y += d.Y
		previous = d
	}
	return append(points, coord(run))
}

// occupied собирает множество клеток, занятых всеми змейками на поле.
func (g *Game) occupied() map[Cell]bool {
	used := make(map[Cell]bool)
	for _, snake := range g.State.Snakes {
		body, _ := Cells(snake, g.Config) // При восстановлении движка снимок уже прошёл проверку.
		for _, a := range body {
			used[a] = true
		}
	}
	return used
}

// spawn ищет свободный от змей квадрат 5×5 и подбирает голову и хвост на соседних клетках без
// еды.
func (g *Game) spawn(id int32) *p.GameState_Snake {
	if len(g.State.Snakes) >= 4 {
		return nil
	}
	used := g.occupied()
	food := make(map[Cell]bool)
	for _, f := range g.State.Foods {
		food[cell(f)] = true
	}
	w, h := g.Config.GetWidth(), g.Config.GetHeight()
	start := rand.Int32N(w * h)
	for i := range w * h {
		pos := (i + start) % (w * h)
		head := Cell{pos % w, pos / w}
		if food[head] {
			continue
		}
		free := true
		for y := int32(-2); y <= 2 && free; y++ {
			for x := int32(-2); x <= 2; x++ {
				if used[head.move(Cell{x, y}, g.Config)] {
					free = false
					break
				}
			}
		}
		if !free {
			continue
		}
		for _, index := range rand.Perm(4) {
			dir := p.Direction(index + 1)
			d := step[dir]
			offset := Cell{-d.X, -d.Y}
			if !food[head.move(offset, g.Config)] {
				return &p.GameState_Snake{PlayerId: proto.Int32(id), HeadDirection: dir.Enum(), Points: []*p.GameState_Coord{coord(head), coord(offset)}}
			}
		}
	}
	return nil
}

// refill случайно размещает недостающую еду на свободных клетках до цели «запас плюс число
// змеек».
func (g *Game) refill() {
	missing := int(g.Config.GetFoodStatic()) + len(g.State.Snakes) - len(g.State.Foods)
	if missing <= 0 {
		return
	}
	used := g.occupied()
	for _, f := range g.State.Foods {
		used[cell(f)] = true
	}
	var free []Cell
	for y := range g.Config.GetHeight() {
		for x := range g.Config.GetWidth() {
			at := Cell{x, y}
			if !used[at] {
				free = append(free, at)
			}
		}
	}
	for range min(missing, len(free)) {
		i := rand.IntN(len(free))
		g.State.Foods = append(g.State.Foods, coord(free[i]))
		free[i] = free[len(free)-1]
		free = free[:len(free)-1]
	}
}
