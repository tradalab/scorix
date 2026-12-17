package memory

import (
	"github.com/tradalab/scorix/auth/identity"

	"context"
	"slices"
	"sync"
	"time"
)

// Pending is a PendingStore in one process's memory; replicas each see only their own. Now,
// when set, is the clock Put drops expired entries by.
type Pending struct {
	Now   func() time.Time
	mu    sync.Mutex
	kinds map[string]map[string]identity.Pending
}

var _ identity.PendingStore = (*Pending)(nil)

func NewPending() *Pending {
	return &Pending{kinds: map[string]map[string]identity.Pending{}}
}

func (m *Pending) Put(_ context.Context, p identity.Pending) error {
	now := time.Now()
	if m.Now != nil {
		now = m.Now()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	entries := m.kinds[p.Kind]
	if entries == nil {
		entries = map[string]identity.Pending{}
		m.kinds[p.Kind] = entries
	}
	var oldest, oldestOfIP string
	var at, atOfIP time.Time
	ofIP := 0
	for k, e := range entries {
		if !now.Before(e.Expires) {
			delete(entries, k)
			continue
		}
		if k == p.Key {
			continue
		}
		if at.IsZero() || e.Expires.Before(at) {
			oldest, at = k, e.Expires
		}
		if p.IP != "" && e.IP == p.IP {
			ofIP++
			if atOfIP.IsZero() || e.Expires.Before(atOfIP) {
				oldestOfIP, atOfIP = k, e.Expires
			}
		}
	}
	_, replacing := entries[p.Key]
	switch {
	case replacing:
	case ofIP >= identity.PendingPerIP:
		delete(entries, oldestOfIP)
	case len(entries) >= identity.PendingLimit && !p.Evict:
		return identity.ErrPendingFull
	case len(entries) >= identity.PendingLimit:
		delete(entries, oldest)
	}
	p.Value, p.Evict = slices.Clone(p.Value), false
	entries[p.Key] = p
	return nil
}

func (m *Pending) Get(_ context.Context, kind, key string, now time.Time) (identity.Pending, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.kinds[kind][key]
	if !ok || !now.Before(e.Expires) {
		return identity.Pending{}, identity.ErrNoPending
	}
	e.Value = slices.Clone(e.Value)
	return e, nil
}

func (m *Pending) Take(_ context.Context, kind, key string, now time.Time) (identity.Pending, error) {
	m.mu.Lock()
	e, ok := m.kinds[kind][key]
	delete(m.kinds[kind], key)
	m.mu.Unlock()
	if !ok || !now.Before(e.Expires) {
		return identity.Pending{}, identity.ErrNoPending
	}
	return e, nil
}

func (m *Pending) Fail(_ context.Context, kind, key string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.kinds[kind][key]
	if !ok {
		return 0, identity.ErrNoPending
	}
	e.Attempts++
	m.kinds[kind][key] = e
	return e.Attempts, nil
}

func (m *Pending) Delete(_ context.Context, kind, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.kinds[kind], key)
	return nil
}

// Len is how many entries of kind are held, expired ones included until the next Put.
func (m *Pending) Len(kind string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.kinds[kind])
}
