package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/netip"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/net/ipv4"
	"google.golang.org/protobuf/proto"
	"lab4/game"
	pb "lab4/protocol"
	"lab4/session"
)

const courseHost = "snakes.ippolitov.me"
const maxDatagram = 1200

var group = netip.MustParseAddrPort("239.192.0.4:9193")

type listing struct {
	addr   netip.AddrPort
	game   *pb.GameAnnouncement
	source string
	seen   time.Time
}

type network struct {
	mu                sync.Mutex // Serializes the node, socket replacement and catalog updates.
	node              *session.Node
	socket, multicast *net.UDPConn
	ifaces            []net.Interface
	course            netip.AddrPort
	courseSeen        time.Time
	receivedAt        netip.AddrPort
	games             map[string]listing
	sendError         error
	cancel            context.CancelFunc
	workers           sync.WaitGroup
}

func interfaces() []net.Interface {
	all, _ := net.Interfaces()
	var result []net.Interface
	for _, iface := range all {
		if iface.Flags&(net.FlagUp|net.FlagMulticast) != net.FlagUp|net.FlagMulticast {
			continue
		}
		addrs, _ := iface.Addrs()
		for _, a := range addrs {
			if ipnet, ok := a.(*net.IPNet); ok && ipnet.IP.To4() != nil {
				result = append(result, iface)
				break
			}
		}
	}
	return result
}

func startNetwork() (*network, error) {
	ctx, cancel := context.WithCancel(context.Background())
	n := &network{cancel: cancel, games: make(map[string]listing), ifaces: interfaces()}
	n.node = session.New(n.send, n.local)
	if err := n.rotate(); err != nil {
		cancel()
		return nil, err
	}
	// ListenMulticastUDP enables port sharing and joins the first working interface.
	for i := range n.ifaces {
		iface := &n.ifaces[i]
		if n.multicast == nil {
			conn, err := net.ListenMulticastUDP("udp4", iface, net.UDPAddrFromAddrPort(group))
			if err == nil {
				n.multicast = conn
				continue
			}
			log.Printf("multicast %s: %v", iface.Name, err)
		} else if err := ipv4.NewPacketConn(n.multicast).JoinGroup(iface, net.UDPAddrFromAddrPort(group)); err != nil {
			log.Printf("multicast %s: %v", iface.Name, err)
		}
	}
	if n.multicast != nil {
		n.reader(n.multicast, true)
	}
	n.workers.Add(2)
	go n.resolve(ctx)
	go n.run(ctx)
	return n, nil
}

func (n *network) rotate() error {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{})
	if err != nil {
		return err
	}
	if n.socket != nil {
		n.socket.Close()
	}
	n.socket = conn
	n.reader(conn, false)
	return nil
}

func (n *network) close() {
	n.cancel()
	n.mu.Lock()
	n.socket.Close()
	if n.multicast != nil {
		n.multicast.Close()
	}
	n.mu.Unlock()
	n.workers.Wait()
}

func (n *network) resolve(ctx context.Context) {
	defer n.workers.Done()
	for {
		attempt, cancel := context.WithTimeout(ctx, 3*time.Second)
		ips, err := net.DefaultResolver.LookupNetIP(attempt, "ip4", courseHost)
		cancel()
		wait := 10 * time.Second
		if err == nil && len(ips) > 0 {
			n.mu.Lock()
			n.course = netip.AddrPortFrom(ips[0].Unmap(), 9193)
			n.mu.Unlock()
			wait = 5 * time.Minute
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// The destination address of this datagram identifies our endpoint even on
// a multihomed machine. Before the Join ACK it binds the snapshot to our ID.
func (n *network) local(_ netip.AddrPort) netip.AddrPort { return n.receivedAt }

func (n *network) reader(conn *net.UDPConn, multicast bool) {
	n.workers.Add(1)
	go func() {
		defer n.workers.Done()
		buf := make([]byte, maxDatagram+1)
		socket := ipv4.NewPacketConn(conn)
		if !multicast {
			_ = socket.SetControlMessage(ipv4.FlagDst, true)
		}
		for {
			size, cm, src, err := socket.ReadFrom(buf)
			if err != nil {
				if errors.Is(err, net.ErrClosed) {
					return
				}
				// UDP may report a transient ICMP error or a truncated datagram.
				time.Sleep(10 * time.Millisecond)
				continue
			}
			if size > maxDatagram {
				continue
			}
			var m pb.GameMessage
			err = (proto.UnmarshalOptions{DiscardUnknown: true, RecursionLimit: 32}).Unmarshal(buf[:size], &m)
			if err != nil || m.GetProtocolVersion() != 2 || m.GetMsgSeq() < 0 || m.Type == nil {
				continue
			}
			n.mu.Lock()
			if multicast || conn == n.socket {
				n.receivedAt = netip.AddrPort{}
				if cm != nil {
					if dst, ok := netip.AddrFromSlice(cm.Dst); ok {
						n.receivedAt = netip.AddrPortFrom(dst.Unmap(), conn.LocalAddr().(*net.UDPAddr).AddrPort().Port())
					}
				}
				addr := src.(*net.UDPAddr).AddrPort()
				n.receive(netip.AddrPortFrom(addr.Addr().Unmap(), addr.Port()), &m, multicast)
			}
			n.checkSend()
			n.mu.Unlock()
		}
	}()
}

func encode(m *pb.GameMessage) ([]byte, error) {
	b, err := proto.Marshal(m)
	if err == nil && len(b) > maxDatagram {
		return nil, fmt.Errorf("размер пакета %d превышает 1200 байт", len(b))
	}
	return b, err
}

func (n *network) send(to netip.AddrPort, m *pb.GameMessage) {
	b, err := encode(m)
	if err != nil {
		n.sendError = err
		return
	}
	if to == group {
		socket := ipv4.NewPacketConn(n.socket)
		for i := range n.ifaces {
			if socket.SetMulticastInterface(&n.ifaces[i]) == nil {
				_, _ = n.socket.WriteToUDPAddrPort(b, to)
			}
		}
	} else {
		_, _ = n.socket.WriteToUDPAddrPort(b, to)
	}
}
func (n *network) checkSend() {
	if n.sendError != nil {
		n.node.Abort(n.sendError.Error())
		n.sendError = nil
	}
}

// One local UDP socket can announce through several interfaces. Keep its port
// in the catalog key and keep the actual reachable address in listing.addr.
func (n *network) catalogID(addr netip.AddrPort, name string) string {
	if addr.IsValid() && addr != n.course && n.localAddress(addr.Addr()) {
		return fmt.Sprintf("local:%d/%s", addr.Port(), name)
	}
	return addr.String() + "/" + name
}
func validName(name string, limit int) bool {
	return len(name) > 0 && len(name) <= limit && utf8.ValidString(name)
}

func (n *network) receive(from netip.AddrPort, m *pb.GameMessage, multicast bool) {
	if a := m.GetAnnouncement(); a != nil {
		if multicast && len(a.Games) != 1 {
			return
		}
		source := "lan"
		if !multicast && from == n.course {
			source = "course"
			n.courseSeen = time.Now()
		}
		for _, g := range a.Games {
			validateRoster := game.ValidatePlayers
			if source == "course" {
				validateRoster = game.ValidateCatalogPlayers
			}
			if !validName(g.GetGameName(), 32) || game.ValidateConfig(g.Config) != nil || validateRoster(g.Players) != nil {
				continue
			}
			n.node.Seen(from, g)
			id := n.catalogID(from, g.GetGameName())
			if _, exists := n.games[id]; exists || len(n.games) < 2048 {
				n.games[id] = listing{from, g, source, time.Now()}
			}
		}
		return
	}
	if multicast && m.GetDiscover() == nil {
		return
	}
	if m.GetDiscover() != nil {
		n.announce(from)
		return
	}
	if validName(m.GetGameName(), 32) {
		n.node.Handle(from, m)
	}
}
func (n *network) announce(addr netip.AddrPort) {
	if a := n.node.Advert(); a != nil {
		m := n.node.Envelope()
		if m == nil {
			return
		}
		m.Type = &pb.GameMessage_Announcement{Announcement: &pb.GameMessage_AnnouncementMsg{Games: []*pb.GameAnnouncement{a}}}
		n.send(addr, m)
	}
}

func (n *network) run(ctx context.Context) {
	defer n.workers.Done()
	ticker := time.NewTicker(15 * time.Millisecond)
	defer ticker.Stop()
	var last time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			n.mu.Lock()
			n.node.Tick()
			if now.Sub(last) >= time.Second {
				last = now
				n.announce(group)
				if n.course.IsValid() {
					m := n.node.Envelope()
					if m != nil {
						m.Type = &pb.GameMessage_Discover{Discover: &pb.GameMessage_DiscoverMsg{}}
						n.send(n.course, m)
					}
				}
			}
			for id, g := range n.games {
				if now.Sub(g.seen) >= 3*time.Second {
					delete(n.games, id)
				}
			}
			n.checkSend()
			n.mu.Unlock()
		}
	}
}

func (n *network) localAddress(a netip.Addr) bool {
	if a.IsLoopback() {
		return true
	}
	for _, iface := range n.ifaces {
		addrs, _ := iface.Addrs()
		for _, ip := range addrs {
			if prefix, err := netip.ParsePrefix(ip.String()); err == nil && prefix.Addr() == a {
				return true
			}
		}
	}
	return false
}
