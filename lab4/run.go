package main

import (
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"time"

	"lab4/game"
	pb "lab4/protocol"

	"golang.org/x/net/netutil"
	"google.golang.org/protobuf/proto"
)

//go:embed web
var assets embed.FS

type action struct {
	Action, Name, Game, ID, Status, Direction string
	Width, Height, FoodStatic, Delay          int32
}

// status переводит строку из браузера в статус PLAYING или VIEWING.
func status(value string) (pb.PlayerStatus, error) {
	v, ok := pb.PlayerStatus_value[value]
	if !ok {
		return 0, errors.New("неизвестный статус")
	}
	return pb.PlayerStatus(v), nil
}

// act выполняет действие из интерфейса: выбор игры, управление змейкой или выход из сессии.
func (n *network) act(a action) error {
	node := n.node
	switch a.Action {
	case "create", "server", "join":
		if node.Phase != "" {
			return errors.New("сначала выйдите из текущей игры")
		}
		if !validName(a.Name, 24) {
			return errors.New("имя участника должно занимать от 1 до 24 байт UTF-8")
		}
		if a.Action != "join" && !validName(a.Game, 32) {
			return errors.New("имя игры должно занимать от 1 до 32 байт UTF-8")
		}
		if a.Action == "create" {
			cfg := &pb.GameConfig{Width: proto.Int32(a.Width), Height: proto.Int32(a.Height), FoodStatic: proto.Int32(a.FoodStatic), StateDelayMs: proto.Int32(a.Delay)}
			if err := game.ValidateConfig(cfg); err != nil {
				return err
			}
			if err := n.rotate(); err != nil {
				return err
			}
			if err := node.Create(a.Game, a.Name, cfg); err != nil {
				return err
			}
			n.announce(group)
			return nil
		}
		s := pb.PlayerStatus_PLAYING
		if a.Status != "" {
			var err error
			s, err = status(a.Status)
			if err != nil {
				return err
			}
		}
		if a.Action == "server" {
			if !n.course.IsValid() {
				return errors.New("пока не удалось найти IPv4-адрес сервера курса")
			}
			if err := n.rotate(); err != nil {
				return err
			}
			return node.Join(n.course, a.Game, a.Name, s, nil)
		}
		g, ok := n.games[a.ID]
		if !ok || time.Since(g.seen) >= 3*time.Second {
			return errors.New("игра исчезла из каталога")
		}
		if err := n.rotate(); err != nil {
			return err
		}
		return node.Join(g.addr, g.game.GetGameName(), a.Name, s, g.game.Config)
	case "deathNote":
		return node.DeathNote(a.Name)
	case "invite":
		if node.Advert() == nil {
			return errors.New("только ведущий может пригласить робота")
		}
		if !n.course.IsValid() {
			return errors.New("сервер курса недоступен")
		}
		n.announce(n.course)
		return nil
	case "status":
		s, err := status(a.Status)
		if err != nil {
			return err
		}
		return node.Status(s)
	case "steer":
		d, ok := pb.Direction_value[a.Direction]
		if !ok {
			return errors.New("неизвестное направление")
		}
		return node.Steer(pb.Direction(d))
	case "leave":
		return node.Leave()
	default:
		return errors.New("неизвестное действие")
	}
}

// handler связывает HTTP-маршруты с интерфейсом, чтением состояния и обработкой команд.
func (n *network) handler() http.Handler {
	mux := http.NewServeMux()
	web, err := fs.Sub(assets, "web")
	if err != nil {
		panic(err)
	}
	mux.Handle("/", http.FileServer(http.FS(web)))
	mux.HandleFunc("GET /api/view", func(w http.ResponseWriter, r *http.Request) {
		n.mu.Lock()
		v := n.view()
		n.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(v)
	})
	mux.HandleFunc("POST /api/action", func(w http.ResponseWriter, r *http.Request) {
		if origin := r.Header.Get("Origin"); origin != "" && origin != "http://"+r.Host {
			http.Error(w, "чужой источник запроса", http.StatusForbidden)
			return
		}
		var a action
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&a); err != nil {
			http.Error(w, "некорректный запрос", http.StatusBadRequest)
			return
		}
		n.mu.Lock()
		err := n.act(a)
		n.checkSend()
		n.mu.Unlock()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	return mux
}

// run открывает локальный веб-интерфейс и запускает сетевой обмен до остановки сервера.
func run() {
	port := flag.Int("port", 8080, "порт локального веб-интерфейса (0 — выбрать свободный)")
	flag.Parse()
	listener, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", *port))
	if err != nil {
		log.Fatal(err)
	}
	defer func(listener net.Listener) {
		err := listener.Close()
		if err != nil {

		}
	}(listener)
	n, err := startNetwork()
	if err != nil {
		log.Fatal(err)
	}
	defer n.close()
	server := &http.Server{Handler: n.handler(), ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, IdleTimeout: 15 * time.Second}
	fmt.Printf("Откройте в браузере http://%s\n", listener.Addr())
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt)
	defer signal.Stop(stop)
	go func() {
		<-stop
		err := server.Close()
		if err != nil {
			return
		}
	}()
	if err := server.Serve(netutil.LimitListener(listener, 32)); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Print(err)
	}
}
