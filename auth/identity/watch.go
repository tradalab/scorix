package identity

import (
	"context"
	"errors"
	"time"
)

type watch struct {
	ended chan struct{}
	refs  int
}

// Watch returns a channel that closes when the session id ends, for a socket that outlives the
// request that opened it; stop releases it. A store without EndNotifier is polled every Poll.
func (s *Sessions) Watch(id [32]byte) (ended <-chan struct{}, stop func()) {
	if n, ok := s.Store.(EndNotifier); ok {
		return n.Ended(id)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.watched == nil {
		s.watched = map[[32]byte]*watch{}
	}
	w, ok := s.watched[id]
	if !ok {
		w = &watch{ended: make(chan struct{})}
		s.watched[id] = w
	}
	w.refs++
	if !s.polling {
		s.polling = true
		go s.pollLoop()
	}
	released := false
	return w.ended, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if released {
			return
		}
		released = true
		w.refs--
		if w.refs == 0 && s.watched[id] == w {
			delete(s.watched, id)
		}
	}
}

func (s *Sessions) pollLoop() {
	t := time.NewTicker(s.poll())
	defer t.Stop()
	for range t.C {
		s.mu.Lock()
		ids := make([][32]byte, 0, len(s.watched))
		for id := range s.watched {
			ids = append(ids, id)
		}
		if len(ids) == 0 {
			s.polling = false
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()
		s.check(ids)
	}
}

func (s *Sessions) check(ids [][32]byte) {
	ctx, cancel := context.WithTimeout(context.Background(), s.poll())
	defer cancel()
	now := s.now()
	for _, id := range ids {
		sess, err := s.Store.Get(ctx, id)
		if err != nil && !errors.Is(err, ErrNoSession) {
			continue
		}
		if err == nil && !now.After(sess.Expires) {
			continue
		}
		s.mu.Lock()
		if w, ok := s.watched[id]; ok {
			close(w.ended)
			delete(s.watched, id)
		}
		s.mu.Unlock()
	}
}
