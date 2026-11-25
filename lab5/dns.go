package main

import (
	"math/rand/v2"
	"strings"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/sys/unix"
)

const (
	dnsTimeout                       = 2 * time.Second
	defaultDNSPort                   = 53
	maxDNSAttempts                   = 3
	maxDNSQueries                    = 1 << 16
	dnsOpCodeQuery dnsmessage.OpCode = 0
)

type query struct {
	c        *client
	name     dnsmessage.Name
	packet   []byte
	attempts int
	pending  bool
	deadline time.Time
}

func (s *server) resolve(c *client, host string) {
	if host == "" || len(s.queries) == maxDNSQueries {
		c.fail(replyHostUnreachable)
		return
	}
	name, e := dnsmessage.NewName(strings.TrimSuffix(host, ".") + ".")
	if e != nil {
		c.fail(replyHostUnreachable)
		return
	}
	id := uint16(rand.Uint32())
	for s.queries[id] != nil {
		id++
	}
	msg := dnsmessage.Message{Header: dnsmessage.Header{ID: id, RecursionDesired: true}, Questions: []dnsmessage.Question{{Name: name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}}}
	packet, e := msg.Pack()
	if e != nil {
		c.fail(replyHostUnreachable)
		return
	}
	c.id = id
	c.state = resolving
	c.deadline = time.Time{} // Срок ожидания DNS хранится у запроса.
	s.queries[id] = &query{c: c, name: name, packet: packet, pending: true, deadline: time.Now().Add(dnsTimeout)}
}
func (s *server) timers(now time.Time) (int, bool) {
	wait := -1
	write := false
	for id, q := range s.queries {
		if !now.Before(q.deadline) {
			if q.pending || q.attempts >= maxDNSAttempts {
				q.c.fail(replyHostUnreachable)
				delete(s.queries, id)
				continue
			}
			q.pending = true
			q.deadline = now.Add(dnsTimeout)
		}
		wait = pollTimeout(wait, q.deadline.Sub(now))
		write = write || q.pending
	}
	return wait, write
}
func (s *server) sendQueries() {
	for id, q := range s.queries {
		if q.pending {
			_, e := unix.Write(s.dns, q.packet)
			if transient(e) {
				return
			}
			if e != nil {
				q.c.fail(replyHostUnreachable)
				delete(s.queries, id)
				continue
			}
			q.attempts++
			q.deadline = time.Now().Add(dnsTimeout)
			q.pending = false
		}
	}
}
func (s *server) answer() {
	n, e := unix.Read(s.dns, s.scratch[:])
	if e != nil {
		return
	}
	var p dnsmessage.Parser
	h, e := p.Start(s.scratch[:n])
	if e != nil || !h.Response || h.OpCode != dnsOpCodeQuery {
		return
	}
	q := s.queries[h.ID]
	if q == nil {
		return
	}
	question, e := p.Question()
	if e != nil || question.Type != dnsmessage.TypeA || question.Class != dnsmessage.ClassINET || !strings.EqualFold(question.Name.String(), q.name.String()) {
		return
	}
	if _, e = p.Question(); e != dnsmessage.ErrSectionDone {
		return
	}
	delete(s.queries, h.ID)
	aliases := map[string]string{}
	ips := map[string][4]byte{}
	for h.RCode == dnsmessage.RCodeSuccess {
		r, e := p.Answer()
		if e != nil {
			break
		}
		if r.Header.Class != dnsmessage.ClassINET {
			continue
		}
		key := strings.ToLower(r.Header.Name.String())
		switch body := r.Body.(type) {
		case *dnsmessage.AResource:
			ips[key] = body.A
		case *dnsmessage.CNAMEResource:
			aliases[key] = strings.ToLower(body.CNAME.String())
		}
	}
	key := strings.ToLower(q.name.String())
	for key != "" {
		if ip, ok := ips[key]; ok {
			s.connect(q.c, ip)
			return
		}
		next := aliases[key]
		delete(aliases, key)
		key = next
	}
	q.c.fail(replyHostUnreachable)
}
