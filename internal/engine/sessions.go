package engine

import (
	"context"
	"net"
	"strings"
	"sync"
)

// Capture the admission generation before authentication. Even if a successful
// password check races a reset, it cannot register a stale session afterwards.
type sessions struct {
	mu      sync.Mutex
	epoch   uint64
	revoked map[string]uint64
	live    map[*connection]string
}
type connection struct {
	raw    net.Conn
	cancel context.CancelFunc
}

func (s *sessions) track(raw net.Conn, cancel context.CancelFunc) (func(string) bool, func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.live == nil {
		s.live = make(map[*connection]string)
		s.revoked = make(map[string]uint64)
	}
	born := s.epoch
	c := &connection{raw, cancel}
	bind := func(id string) bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		if id == "" || s.revoked[id] > born {
			return false
		}
		if old, ok := s.live[c]; ok {
			return old == id
		}
		s.live[c] = id
		return true
	}
	return bind, func() { s.mu.Lock(); delete(s.live, c); s.mu.Unlock() }
}

func (s *sessions) revoke(id string) {
	s.mu.Lock()
	if s.live == nil {
		s.mu.Unlock()
		return
	}
	s.epoch++
	s.revoked[id] = s.epoch
	var closing []*connection
	for c, owner := range s.live {
		if owner == id {
			closing = append(closing, c)
			delete(s.live, c)
		}
	}
	s.mu.Unlock()
	for _, c := range closing {
		if c.cancel != nil {
			c.cancel()
		}
		c.raw.Close()
	}
}

func (e *Engine) TrackSMTP(raw net.Conn, cancel context.CancelFunc) (func(string) bool, func()) {
	bind, release := e.sessions.track(raw, cancel)
	return func(email string) bool { return bind(account(strings.ToLower(email))) }, release
}
