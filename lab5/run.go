package main

import (
	"bytes"
	"container/list"
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const (
	acceptRetryDelay = 250 * time.Millisecond
	handshakeTimeout = 15 * time.Second
	connectTimeout   = 30 * time.Second
	replyTimeout     = 5 * time.Second
)

const limit = 64 * 1024

const (
	socksVersion  byte = 0x05
	socksReserved byte = 0x00

	authNoAuthentication    byte = 0x00
	authNoAcceptableMethods byte = 0xFF

	commandConnect byte = 0x01

	addressIPv4   byte = 0x01
	addressDomain byte = 0x03

	replySucceeded          byte = 0x00
	replyGeneralFailure     byte = 0x01
	replyNetworkUnreachable byte = 0x03
	replyHostUnreachable    byte = 0x04
	replyConnectionRefused  byte = 0x05
	replyCommandUnsupported byte = 0x07
	replyAddressUnsupported byte = 0x08
)

// Позиции и размеры полей сообщений SOCKS5, в байтах.
const (
	versionOffset = 0

	greetingMethodCountOffset = 1
	greetingHeaderSize        = 2
	greetingMethodsOffset     = greetingHeaderSize

	requestCommandOffset     = 1
	requestReservedOffset    = 2
	requestAddressTypeOffset = 3
	requestHeaderSize        = 4
	requestAddressOffset     = requestHeaderSize

	ipv4AddressSize = 4
	portSize        = 2
	ipv4RequestSize = requestHeaderSize + ipv4AddressSize + portSize

	domainLengthOffset    = requestAddressOffset
	domainLengthSize      = 1
	domainNameOffset      = domainLengthOffset + domainLengthSize
	domainRequestBaseSize = domainNameOffset + portSize
)

type phase int

const (
	greeting phase = iota
	request
	resolving
	connecting
	relay
	closing
)

type client struct {
	slot, timerIndex             int
	deadline                     time.Time
	remoteAddr                   netip.AddrPort
	fd, peer, port               int
	state                        phase
	up, down                     []byte
	eof, peerEOF, shut, peerShut bool
	id                           uint16
}
type server struct {
	poll                pollSet
	dnsQueue, dnsTimers list.List
	dnsWriteRetryAt     time.Time
	verbose             bool
	listener, dns       int
	clients             map[int]*client
	queries             map[uint16]*query
	scratch             [limit]byte
}

func socket(kind int) (int, error) {
	fd, e := unix.Socket(unix.AF_INET, kind, 0)
	if e != nil {
		return -1, e
	}
	if e = unix.SetNonblock(fd, true); e != nil {
		err := unix.Close(fd)
		if err != nil {
			return 0, err
		}
		return -1, e
	}
	return fd, nil
}
func tcpNoDelay(fd int) error { return unix.SetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_NODELAY, 1) }

func transient(e error) bool { return e == unix.EAGAIN || e == unix.EINTR }
func (s *server) logClient(c *client, event string) {
	if s.verbose {
		line := fmt.Sprintf("Клиент %s: %s\n", event, c.remoteAddr)
		_, _ = unix.Write(unix.Stderr, []byte(line))
	}
}

func (s *server) drop(c *client) {
	if s.clients[c.fd] != c {
		return
	}
	if q := s.queries[c.id]; q != nil && q.c == c {
		s.removeQuery(c.id)
	}
	// Убираем сессию из poll до закрытия обоих сокетов.
	s.poll.remove(c)
	delete(s.clients, c.fd)
	_ = unix.Close(c.fd)
	if c.peer >= 0 {
		_ = unix.Close(c.peer)
	}
}
func (c *client) startClosing() {
	c.state = closing
	// Ограничиваем время на отправку последнего ответа клиенту.
	c.deadline = time.Now().Add(replyTimeout)
}

func (c *client) fail(code byte) {
	if c.peer >= 0 {
		_ = unix.Close(c.peer)
		c.peer = -1
	}
	c.down = append(c.down, socksVersion, code, socksReserved, addressIPv4, 0, 0, 0, 0, 0, 0)
	c.startClosing()
}
func (s *server) connect(c *client, ip [ipv4AddressSize]byte) {
	fd, e := socket(unix.SOCK_STREAM)
	if e != nil {
		c.fail(replyGeneralFailure)
		return
	}
	c.peer = fd
	if err := tcpNoDelay(fd); err != nil {
		c.fail(replyGeneralFailure)
		return
	}
	e = unix.Connect(fd, &unix.SockaddrInet4{Addr: ip, Port: c.port})
	c.deadline = time.Now().Add(connectTimeout)
	c.state = connecting
	if e == nil {
		s.connected(c)
	} else if e != unix.EINPROGRESS {
		c.connectError(e)
	}
}
func (c *client) connectError(e error) {
	code := replyGeneralFailure
	switch e {
	case unix.ECONNREFUSED:
		code = replyConnectionRefused
	case unix.ENETUNREACH:
		code = replyNetworkUnreachable
	case unix.EHOSTUNREACH:
		code = replyHostUnreachable
	}
	c.fail(code)
}
func (s *server) connected(c *client) {
	a, e := unix.Getsockname(c.peer)
	if e != nil {
		c.fail(replyGeneralFailure)
		return
	}
	v := a.(*unix.SockaddrInet4)
	c.down = append(c.down, socksVersion, replySucceeded, socksReserved, addressIPv4)
	c.down = append(c.down, v.Addr[:]...)
	c.down = binary.BigEndian.AppendUint16(c.down, uint16(v.Port))
	c.deadline = time.Time{}
	c.state = relay
	// После CONNECT передаём отложенный FIN, если очередь уже пуста.
	s.finishRelay(c)
}
func (s *server) parse(c *client) {
	b := c.up
	if c.state == greeting {
		if len(b) < greetingHeaderSize {
			return
		}
		n := greetingHeaderSize + int(b[greetingMethodCountOffset])
		if len(b) < n {
			return
		}
		if b[versionOffset] != socksVersion || !bytes.Contains(b[greetingMethodsOffset:n], []byte{authNoAuthentication}) {
			c.down = append(c.down, socksVersion, authNoAcceptableMethods)
			c.startClosing()
			return
		}
		c.down = append(c.down, socksVersion, authNoAuthentication)
		c.state = request
		b = b[n:]
		c.up = b
	}
	if c.state != request || len(b) < requestHeaderSize {
		return
	}
	if b[versionOffset] != socksVersion || b[requestReservedOffset] != socksReserved {
		c.fail(replyGeneralFailure)
		return
	}
	if b[requestCommandOffset] != commandConnect {
		c.fail(replyCommandUnsupported)
		return
	}
	n := ipv4RequestSize
	switch b[requestAddressTypeOffset] {
	case addressIPv4:
	case addressDomain:
		if len(b) < domainNameOffset {
			return
		}
		n = domainRequestBaseSize + int(b[domainLengthOffset])
	default:
		c.fail(replyAddressUnsupported)
		return
	}
	if len(b) < n {
		return
	}
	c.port = int(binary.BigEndian.Uint16(b[n-portSize : n]))
	c.up = b[n:]
	if b[requestAddressTypeOffset] == addressIPv4 {
		s.connect(c, [ipv4AddressSize]byte(b[requestAddressOffset:requestAddressOffset+ipv4AddressSize]))
	} else {
		s.resolve(c, string(b[domainNameOffset:n-portSize]))
	}
}
func (s *server) io(c *client, peer bool, events int16) {
	// Удаляем сессию, иначе poll снова вернёт тот же недействительный fd.
	if events&unix.POLLNVAL != 0 {
		s.drop(c)
		return
	}
	fd := c.fd
	in, out := &c.up, &c.down
	end := &c.eof
	if peer { //peer==true - сокет сервера false - сокет браузера
		fd = c.peer
		in, out = &c.down, &c.up
		end = &c.peerEOF
		if c.state == connecting {
			errno, e := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_ERROR)
			if e != nil {
				c.fail(replyGeneralFailure)
			} else if errno != 0 {
				c.connectError(unix.Errno(errno))
			} else {
				s.connected(c)
			}
			return
		}
	}
	if events&(unix.POLLOUT|unix.POLLHUP) != 0 && len(*out) > 0 {
		n, e := unix.Write(fd, *out)
		if e != nil && (!transient(e) || (e == unix.EAGAIN && events&unix.POLLHUP != 0)) {
			s.drop(c)
			return
		}
		if n > 0 {
			*out = (*out)[n:]

		}
	}
	if events&(unix.POLLIN|unix.POLLHUP) != 0 && !*end && c.state != closing && len(*in) < limit {
		n, e := unix.Read(fd, s.scratch[:limit-len(*in)])
		if e != nil && !transient(e) {
			s.drop(c)
			return
		}
		if n > 0 {
			*in = append(*in, s.scratch[:n]...)

			if !peer {
				s.parse(c)
			}
		} else if e == nil {
			*end = true
		}
	}
	if events&unix.POLLERR != 0 {
		s.drop(c)
		return
	}
	if c.eof && c.state <= request {
		c.startClosing()
	}
	if c.state == closing && len(c.down) == 0 {
		s.drop(c)
		return
	}
	if c.state == relay {
		s.finishRelay(c)
	}
}

func (s *server) finishRelay(c *client) {
	if c.eof && len(c.up) == 0 && !c.peerShut {
		err := unix.Shutdown(c.peer, unix.SHUT_WR)
		if err != nil {
			s.drop(c)
			return
		}
		c.peerShut = true
	}
	if c.peerEOF && len(c.down) == 0 && !c.shut {
		err := unix.Shutdown(c.fd, unix.SHUT_WR)
		if err != nil {
			s.drop(c)
			return
		}
		c.shut = true
	}
	if c.shut && c.peerShut {
		s.drop(c)
		s.logClient(c, "отключился")
	}
}

func interest(read, write bool) int16 {
	var v int16
	if read {
		v |= unix.POLLIN
	}
	if write {
		v |= unix.POLLOUT
	}
	return v
}

func (s *server) expireSession(c *client, now time.Time) bool {
	if c.deadline.IsZero() || now.Before(c.deadline) {
		return false
	}
	if c.state == connecting {
		c.fail(replyHostUnreachable)
		return false
	}
	s.drop(c)
	return true
}

func pollTimeout(wait int, remaining time.Duration) int {
	ms := int((remaining + time.Millisecond - 1) / time.Millisecond)
	if wait < 0 || ms < wait {
		return ms
	}
	return wait
}

func (s *server) loop() error {
	type endpoint struct {
		c      *client
		peer   bool
		events int16
	}
	s.poll.fds = make([]unix.PollFd, 2)
	var ready []endpoint
	var retryAcceptAt time.Time
	for {
		now := time.Now()
		timeout, wantWrite := s.timers(now)
		listener := s.listener
		if remaining := retryAcceptAt.Sub(now); remaining > 0 {
			listener = -1
			timeout = pollTimeout(timeout, remaining)
		}
		timeout = s.sessionTimeout(now, timeout)
		fds := s.poll.fds
		fds[0] = pollFD(listener, unix.POLLIN)
		fds[1] = pollFD(s.dns, interest(true, wantWrite))
		n, e := unix.Poll(fds, timeout)
		if e == unix.EINTR {
			continue
		}
		if e != nil {
			return e
		}
		// Обработчики могут удалить клиента и переставить слоты poll.
		// Сначала сохраняем только готовые события.
		ready = ready[:0]
		listenerEvents, dnsEvents := fds[0].Revents, fds[1].Revents
		if listenerEvents != 0 {
			n--
		}
		if dnsEvents != 0 {
			n--
		}
		for i := 2; n > 0 && i < len(fds); i++ {
			if ev := fds[i].Revents; ev != 0 {
				ready = append(ready, endpoint{s.poll.owners[(i-2)/2], i%2 == 1, ev})
				n--
			}
		}
		if listenerEvents != 0 {
			fd, remote, e := unix.Accept(s.listener)
			if e == nil {
				if unix.SetNonblock(fd, true) == nil && tcpNoDelay(fd) == nil {
					addr := remote.(*unix.SockaddrInet4)
					c := &client{slot: -1, timerIndex: -1, fd: fd, peer: -1, deadline: time.Now().Add(handshakeTimeout), remoteAddr: netip.AddrPortFrom(netip.AddrFrom4(addr.Addr), uint16(addr.Port))}
					s.clients[fd] = c
					s.refresh(c)
					s.logClient(c, "подключился")
				} else {
					err := unix.Close(fd)
					if err != nil {
						return err
					}
				}
			} else if e == unix.EMFILE || e == unix.ENFILE {
				// При нехватке дескрипторов откладываем только приём новых клиентов.
				retryAcceptAt = time.Now().Add(acceptRetryDelay)
			} else if !transient(e) && e != unix.ECONNABORTED {
				return e
			}
		}
		if dnsEvents&(unix.POLLIN|unix.POLLERR) != 0 {
			s.answer()
		}
		if dnsEvents&unix.POLLOUT != 0 {
			s.sendQueries()
		}
		for _, p := range ready {
			if s.clients[p.c.fd] == p.c {
				s.io(p.c, p.peer, p.events)
				s.refresh(p.c)
			}
		}
		clear(ready)
	}
}
func serve() error {
	var args []string
	verbose := false
	for _, arg := range os.Args[1:] {
		if arg == "-v" {
			verbose = true
		} else {
			args = append(args, arg)
		}
	}
	if len(args) < 1 || len(args) > 2 {
		return errors.New("usage: lab5 PORT [DNS_IP:PORT] [-v]")
	}
	port, e := strconv.Atoi(args[0])
	if e != nil || port < 1 || port > 65535 {
		return errors.New("invalid port")
	}
	var resolver netip.AddrPort
	if len(args) == 2 {
		resolver, e = netip.ParseAddrPort(args[1])
	} else {
		data, err := os.ReadFile("/etc/resolv.conf")
		if err != nil {
			return err
		}
		for line := range strings.SplitSeq(string(data), "\n") {
			f := strings.Fields(line)
			if len(f) >= 2 && f[0] == "nameserver" {
				ip, err := netip.ParseAddr(f[1])
				if err == nil && ip.Is4() {
					resolver = netip.AddrPortFrom(ip, defaultDNSPort)
					break
				}
			}
		}
	}
	if e != nil || !resolver.Addr().Is4() || resolver.Port() == 0 {
		return errors.New("expected IPv4 DNS resolver with port")
	}
	if verbose {
		flags, err := unix.FcntlInt(uintptr(unix.Stderr), unix.F_GETFL, 0)
		if err != nil {
			return err
		}
		if flags&unix.O_NONBLOCK == 0 {
			if err := unix.SetNonblock(unix.Stderr, true); err != nil {
				return err
			}
			defer func(fd int, nonblocking bool) {
				err := unix.SetNonblock(fd, nonblocking)
				if err != nil {

				}
			}(unix.Stderr, false)
		}
	}
	s := server{verbose: verbose, clients: make(map[int]*client), queries: make(map[uint16]*query)}
	s.listener, e = socket(unix.SOCK_STREAM)
	if e != nil {
		return e
	}
	defer func(fd int) {
		err := unix.Close(fd)
		if err != nil {

		}
	}(s.listener)
	err := unix.SetsockoptInt(s.listener, unix.SOL_SOCKET, unix.SO_REUSEADDR, 1)
	if err != nil {
		return err
	}
	if e = unix.Bind(s.listener, &unix.SockaddrInet4{Port: port}); e != nil {
		return e
	}
	if e = unix.Listen(s.listener, 128); e != nil {
		return e
	}
	s.dns, e = socket(unix.SOCK_DGRAM)
	if e != nil {
		return e
	}
	defer func(fd int) {
		err := unix.Close(fd)
		if err != nil {

		}
	}(s.dns)
	if e = unix.Connect(s.dns, &unix.SockaddrInet4{Addr: resolver.Addr().As4(), Port: int(resolver.Port())}); e != nil {
		return e
	}
	return s.loop()
}
func run() {
	runtime.LockOSThread()
	if e := serve(); e != nil {
		_, _ = fmt.Fprintln(os.Stderr, e)
		os.Exit(1)
	}
}
