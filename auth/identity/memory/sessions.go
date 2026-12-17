package memory

import (
	"github.com/tradalab/scorix/auth/identity"

	"context"
	"slices"
	"sync"
	"time"

	"github.com/tradalab/scorix/kernel"
)

// Sessions keeps sessions in this process only: they end when it stops.
type Sessions struct {
	mu       sync.Mutex
	byID     map[[32]byte]identity.Session
	watchers map[[32]byte][]chan struct{}
}

// NewSessions is an empty Sessions.
func NewSessions() *Sessions {
	return &Sessions{byID: map[[32]byte]identity.Session{}, watchers: map[[32]byte][]chan struct{}{}}
}

func (m *Sessions) Put(_ context.Context, s identity.Session) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.byID[s.ID] = clone(s)
	return nil
}

func (m *Sessions) Get(_ context.Context, id [32]byte) (identity.Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.byID[id]
	if !ok {
		return identity.Session{}, identity.ErrNoSession
	}
	return clone(s), nil
}

func clone(s identity.Session) identity.Session {
	s.Groups = slices.Clone(s.Groups)
	s.Info.Amr = slices.Clone(s.Info.Amr)
	return s
}

func (m *Sessions) Touch(_ context.Context, id [32]byte, seen time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.byID[id]
	if !ok {
		return identity.ErrNoSession
	}
	s.Seen = seen
	m.byID[id] = s
	return nil
}

func (m *Sessions) Restamp(_ context.Context, id [32]byte, stamp string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s, ok := m.byID[id]; ok {
		s.Stamp = stamp
		m.byID[id] = s
	}
	return nil
}

func (m *Sessions) Delete(_ context.Context, id [32]byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deleteLocked(id)
	return nil
}

func (m *Sessions) deleteLocked(id [32]byte) {
	delete(m.byID, id)
	for _, ch := range m.watchers[id] {
		close(ch)
	}
	delete(m.watchers, id)
}

func (m *Sessions) deleteWhere(keep func(identity.Session) bool) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for id, s := range m.byID {
		if !keep(s) {
			m.deleteLocked(id)
			n++
		}
	}
	return n
}

func (m *Sessions) BySubject(_ context.Context, p kernel.Principal) ([]identity.Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []identity.Session
	for _, s := range m.byID {
		if s.Principal == p {
			out = append(out, clone(s))
		}
	}
	return out, nil
}

func (m *Sessions) DeleteBySubject(_ context.Context, p kernel.Principal) (int, error) {
	return m.deleteWhere(func(s identity.Session) bool { return s.Principal != p }), nil
}

func (m *Sessions) DeleteByOIDCSubject(_ context.Context, sub string) (int, error) {
	if sub == "" {
		return 0, nil
	}
	return m.deleteWhere(func(s identity.Session) bool { return s.Subject != sub }), nil
}

func (m *Sessions) DeleteByOIDCSession(_ context.Context, sid string) (int, error) {
	if sid == "" {
		return 0, nil
	}
	return m.deleteWhere(func(s identity.Session) bool { return s.SID != sid }), nil
}

func (m *Sessions) DeleteByOIDCSubjectWithoutSID(_ context.Context, sub string) (int, error) {
	if sub == "" {
		return 0, nil
	}
	return m.deleteWhere(func(s identity.Session) bool { return s.Subject != sub || s.SID != "" }), nil
}

func (m *Sessions) Sweep(_ context.Context, now time.Time) (int, error) {
	return m.deleteWhere(func(s identity.Session) bool { return !s.Expires.Before(now) }), nil
}

// Ended closes the channel as soon as id is deleted from this store.
func (m *Sessions) Ended(id [32]byte) (<-chan struct{}, func()) {
	ch := make(chan struct{})
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.byID[id]; !ok {
		close(ch)
		return ch, func() {}
	}
	m.watchers[id] = append(m.watchers[id], ch)
	return ch, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.watchers[id] = slices.DeleteFunc(m.watchers[id], func(c chan struct{}) bool { return c == ch })
		if len(m.watchers[id]) == 0 {
			delete(m.watchers, id)
		}
	}
}
