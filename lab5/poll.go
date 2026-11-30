package main

import (
	"container/heap"
	"time"

	"golang.org/x/sys/unix"
)

// Два соседних слота на клиента. Первые два слота занимают listener и DNS.
type pollSet struct {
	fds       []unix.PollFd
	owners    []*client
	deadlines sessionDeadlines
}

type sessionDeadlines []*client

func (h sessionDeadlines) Len() int           { return len(h) }
func (h sessionDeadlines) Less(i, j int) bool { return h[i].deadline.Before(h[j].deadline) }
func (h sessionDeadlines) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].timerIndex = i
	h[j].timerIndex = j
}
func (h *sessionDeadlines) Push(v any) { c := v.(*client); c.timerIndex = len(*h); *h = append(*h, c) }
func (h *sessionDeadlines) Pop() any {
	i := len(*h) - 1
	c := (*h)[i]
	(*h)[i] = nil
	*h = (*h)[:i]
	c.timerIndex = -1
	return c
}

func pollFD(fd int, mask int16) unix.PollFd {
	if mask == 0 {
		fd = -1
	}
	return unix.PollFd{Fd: int32(fd), Events: mask}
}

func (s *server) refresh(c *client) {
	if s.clients[c.fd] != c {
		return
	}
	p := &s.poll
	if c.slot < 0 {
		c.slot = len(p.owners)
		p.owners = append(p.owners, c)
		p.fds = append(p.fds, unix.PollFd{}, unix.PollFd{})
	}
	i := 2 + 2*c.slot
	p.fds[i] = pollFD(c.fd, interest(!c.eof && c.state != closing && len(c.up) < limit, len(c.down) > 0))
	p.fds[i+1] = pollFD(c.peer, interest(c.state == relay && !c.peerEOF && len(c.down) < limit, c.state == connecting || c.state == relay && len(c.up) > 0))
	switch {
	case c.deadline.IsZero() && c.timerIndex >= 0:
		heap.Remove(&p.deadlines, c.timerIndex)
	case !c.deadline.IsZero() && c.timerIndex < 0:
		heap.Push(&p.deadlines, c)
	case c.timerIndex >= 0:
		heap.Fix(&p.deadlines, c.timerIndex)
	}
}
func (p *pollSet) remove(c *client) {
	if c.timerIndex >= 0 {
		heap.Remove(&p.deadlines, c.timerIndex)
	}
	last := len(p.owners) - 1
	moved := p.owners[last]
	i, j := 2+2*c.slot, 2+2*last
	copy(p.fds[i:i+2], p.fds[j:j+2])
	p.fds = p.fds[:j]
	p.owners[c.slot] = moved
	moved.slot = c.slot
	p.owners[last] = nil
	p.owners = p.owners[:last]
	c.slot = -1
}
func (s *server) sessionTimeout(now time.Time, wait int) int {
	for len(s.poll.deadlines) > 0 {
		c := s.poll.deadlines[0]
		if now.Before(c.deadline) {
			return pollTimeout(wait, c.deadline.Sub(now))
		}
		if !s.expireSession(c, now) {
			s.refresh(c)
		}
	}
	return wait
}
