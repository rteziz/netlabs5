package game

import (
	"errors"
	"math"
	"net/netip"
	"unicode/utf8"

	p "lab4/protocol"
)

func ValidateConfig(c *p.GameConfig) error {
	if c == nil || c.GetWidth() < 10 || c.GetWidth() > 100 || c.GetHeight() < 10 || c.GetHeight() > 100 {
		return errors.New("ширина и высота поля должны быть от 10 до 100")
	}
	if c.GetFoodStatic() < 0 || c.GetFoodStatic() > 10 {
		return errors.New("запас еды должен быть от 0 до 10")
	}
	if c.GetStateDelayMs() < 100 || c.GetStateDelayMs() > 3000 {
		return errors.New("интервал хода должен быть от 100 до 3000 мс")
	}
	return nil
}

func endpoint(ip string, port int32) (netip.AddrPort, bool) {
	addr, err := netip.ParseAddr(ip)
	if err != nil || !addr.Is4() || port <= 0 || port > 65535 {
		return netip.AddrPort{}, false
	}
	return netip.AddrPortFrom(addr, uint16(port)), true
}

func validName(s string) bool { return len(s) > 0 && len(s) <= 24 && utf8.ValidString(s) }
func validStatus(s p.PlayerStatus) bool {
	return s == p.PlayerStatus_PLAYING || s == p.PlayerStatus_VIEWING
}
func validType(t p.PlayerType) bool { return t == p.PlayerType_HUMAN || t == p.PlayerType_ROBOT }

func ValidatePlayers(list *p.GamePlayers) error {
	return validatePlayers(list, false)
}

// Course listings can omit peer addresses. Joining uses the catalog sender;
// the complete peer topology is validated separately on incoming State.
func ValidateCatalogPlayers(list *p.GamePlayers) error {
	return validatePlayers(list, true)
}

func validatePlayers(list *p.GamePlayers, catalog bool) error {
	players := list.GetPlayers()
	if len(players) < 1 || len(players) > 6 {
		return errors.New("неверное число участников")
	}
	ids := make(map[int32]bool)
	addrs := make(map[netip.AddrPort]bool)
	var masters, deputies, playing int
	for _, v := range players {
		if v == nil || !validName(v.GetName()) || v.GetId() <= 0 || v.GetId() == math.MaxInt32 || ids[v.GetId()] ||
			v.Score == nil || v.GetScore() < 0 || !validType(v.GetType()) || v.Status == nil || !validStatus(v.GetStatus()) || v.Role == nil {
			return errors.New("неверное описание участника")
		}
		ids[v.GetId()] = true
		if v.GetStatus() == p.PlayerStatus_PLAYING {
			playing++
		}
		switch v.GetRole() {
		case p.NodeRole_MASTER:
			masters++
		case p.NodeRole_DEPUTY:
			deputies++
		case p.NodeRole_NORMAL:
		default:
			return errors.New("неизвестная сетевая роль")
		}
		if catalog && v.IpAddress == nil && v.Port == nil {
			continue
		}
		if !catalog && v.GetRole() == p.NodeRole_MASTER {
			if v.IpAddress != nil || v.Port != nil {
				return errors.New("адрес ведущего должен быть в UDP-пакете")
			}
		} else {
			addr, ok := endpoint(v.GetIpAddress(), v.GetPort())
			if !ok || addrs[addr] {
				return errors.New("неверный или повторный адрес участника")
			}
			addrs[addr] = true
		}
	}
	if masters != 1 || deputies != min(1, len(players)-1) || playing > 4 {
		return errors.New("неверный состав участников")
	}
	return nil
}

func ValidateState(c *p.GameConfig, s *p.GameState) error {
	if err := ValidateConfig(c); err != nil {
		return err
	}
	if err := ValidatePlayers(s.GetPlayers()); err != nil {
		return err
	}
	if s.StateOrder == nil || s.GetStateOrder() < 0 || s.GetNextPlayerId() <= 0 || len(s.Snakes) > 4 || len(s.Foods) > int(c.GetFoodStatic())+4 {
		return errors.New("неверные счётчики состояния")
	}
	playing := make(map[int32]bool)
	for _, v := range s.Players.Players {
		if v.GetId() >= s.GetNextPlayerId() {
			return errors.New("счётчик ID меньше выданных ID")
		}
		if v.GetStatus() == p.PlayerStatus_PLAYING {
			playing[v.GetId()] = true
		}
	}
	occupied := make(map[Cell]bool)
	for _, snake := range s.Snakes {
		if !playing[snake.GetPlayerId()] || snake.HeadDirection == nil || !validDirection(snake.GetHeadDirection()) {
			return errors.New("неверный владелец или направление змейки")
		}
		delete(playing, snake.GetPlayerId())
		body, err := Cells(snake, c)
		if err != nil {
			return err
		}
		if body[1].move(step[snake.GetHeadDirection()], c) != body[0] {
			return errors.New("направление не соответствует голове")
		}
		for _, at := range body {
			if occupied[at] {
				return errors.New("змейки пересекаются")
			}
			occupied[at] = true
		}
	}
	if len(playing) > 0 {
		return errors.New("у игрока отсутствует змейка")
	}
	for _, f := range s.Foods {
		at := cell(f)
		if f == nil || !at.onBoard(c) || occupied[at] {
			return errors.New("еда вне поля или клетка занята")
		}
		occupied[at] = true
	}
	if len(s.Foods) < int(c.GetFoodStatic())+len(s.Snakes) && len(occupied) < int(c.GetWidth()*c.GetHeight()) {
		return errors.New("недостаточно еды")
	}
	return nil
}
