package main

import (
	"container/list"
	"math/rand/v2"
	"strings"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/sys/unix"
)

const (
	dnsSendBatch                         = 16
	dnsWriteRetryDelay                   = 100 * time.Millisecond
	dnsTimeout                           = 2 * time.Second
	defaultDNSPort                       = 53
	maxDNSAttempts                       = 3
	maxDNSQueries                        = 1 << 16
	dnsOpCodeQuery     dnsmessage.OpCode = 0
)

type query struct {
	c             *client
	name          dnsmessage.Name
	packet        []byte
	attempts      int
	queued, timer *list.Element
	deadline      time.Time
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
	q := &query{c: c, name: name, packet: packet}
	s.queries[id] = q
	q.queued = s.dnsQueue.PushBack(q)
	q.timer = s.dnsTimers.PushBack(q)
	q.deadline = time.Now().Add(dnsTimeout)
}

func (s *server) removeQuery(id uint16) {
	q := s.queries[id]
	if q.queued != nil {
		s.dnsQueue.Remove(q.queued)
	}
	s.dnsTimers.Remove(q.timer)
	delete(s.queries, id)
}

func (s *server) failQuery(q *query) {
	s.removeQuery(q.c.id)
	q.c.fail(replyHostUnreachable)
	s.refresh(q.c)
}

func (s *server) timers(now time.Time) (int, bool) {
	wait := -1
	// Интервал у всех DNS-таймеров одинаков, новый срок всегда в конце.
	for front := s.dnsTimers.Front(); front != nil; front = s.dnsTimers.Front() {
		q := front.Value.(*query)
		if now.Before(q.deadline) {
			wait = pollTimeout(wait, q.deadline.Sub(now))
			break
		}
		if q.queued != nil || q.attempts >= maxDNSAttempts {
			s.failQuery(q)
			continue
		}
		q.queued = s.dnsQueue.PushBack(q)
		q.deadline = now.Add(dnsTimeout)
		s.dnsTimers.MoveToBack(q.timer)
	}
	if s.dnsQueue.Len() == 0 {
		return wait, false
	}
	if now.Before(s.dnsWriteRetryAt) {
		return pollTimeout(wait, s.dnsWriteRetryAt.Sub(now)), false
	}
	return wait, true
}

func (s *server) sendQueries() {
	for i := 0; i < dnsSendBatch && s.dnsQueue.Len() > 0; i++ {
		q := s.dnsQueue.Front().Value.(*query)
		_, err := unix.Write(s.dns, q.packet)
		if transient(err) {
			return
		}
		if err == unix.ECONNREFUSED {
			// ICMP-ошибка может относиться к предыдущей датаграмме общего сокета.
			s.dnsQueue.MoveToBack(q.queued)
			// Пока длится пауза, poll ждёт таймер или чтение с общего сокета.
			s.dnsWriteRetryAt = time.Now().Add(dnsWriteRetryDelay)
			return
		}
		if err != nil {
			s.failQuery(q)
			continue
		}
		s.dnsQueue.Remove(q.queued)
		q.queued = nil
		q.attempts++
		q.deadline = time.Now().Add(dnsTimeout)
		s.dnsTimers.MoveToBack(q.timer)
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
	if q == nil || q.attempts == 0 {
		return
	}
	question, e := p.Question()
	if e != nil || question.Type != dnsmessage.TypeA || question.Class != dnsmessage.ClassINET || !strings.EqualFold(question.Name.String(), q.name.String()) {
		return
	}
	if _, e = p.Question(); e != dnsmessage.ErrSectionDone {
		return
	}
	s.removeQuery(h.ID)
	defer s.refresh(q.c)
	aliases := map[string]string{}
	ips := map[string][4]byte{}
	for h.RCode == dnsmessage.RCodeSuccess {
		r, e := p.Answer()
		if e == dnsmessage.ErrSectionDone {
			break
		}
		if e != nil {
			if h.Truncated {
				break
			} // Используем целые записи из усечённой датаграммы.
			q.c.fail(replyHostUnreachable)
			return
		}
		if r.Header.Class != dnsmessage.ClassINET {
			continue
		}
		key := strings.ToLower(r.Header.Name.String())
		switch body := r.Body.(type) {
		case *dnsmessage.AResource:
			ips[key] = body.A
		case *dnsmessage.CNAMEResource:
			target := strings.ToLower(body.CNAME.String())
			if previous, exists := aliases[key]; exists && previous != target {
				// У одного имени не может быть двух разных целей CNAME.
				q.c.fail(replyHostUnreachable)
				return
			}
			aliases[key] = target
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
