package memory

import (
	"github.com/tradalab/scorix/auth/identity"

	"context"
	"sort"
	"sync"
	"time"
)

// Outbox is an Outbox in this process only: it survives no restart and suits tests.
type Outbox struct {
	mu      sync.Mutex
	next    int64
	entries map[int64]*memoryEntry
}

type memoryEntry struct {
	identity.OutboxEntry
	lease time.Time
	dead  bool
}

func (m *Outbox) Add(ctx context.Context, sink string, e identity.Event) error {
	identity.AfterCommit(ctx, func(context.Context) { m.add(sink, e) })
	return nil
}

func (m *Outbox) add(sink string, e identity.Event) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.entries == nil {
		m.entries = map[int64]*memoryEntry{}
	}
	m.next++
	m.entries[m.next] = &memoryEntry{OutboxEntry: identity.OutboxEntry{ID: m.next, DeliveryID: identity.NewDeliveryID(), Sink: sink, Event: e}}
}

func (m *Outbox) Claim(_ context.Context, now time.Time, lease time.Duration, limit int) ([]identity.OutboxEntry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []identity.OutboxEntry
	for _, e := range m.entries {
		if !e.dead && !e.NextAt.After(now) && !e.lease.After(now) {
			out = append(out, e.OutboxEntry)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	if len(out) > limit {
		out = out[:limit]
	}
	for _, e := range out {
		m.entries[e.ID].lease = now.Add(lease)
	}
	return out, nil
}

func (m *Outbox) Delivered(_ context.Context, id int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.entries, id)
	return nil
}

func (m *Outbox) Retry(_ context.Context, id int64, next time.Time, lastErr string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entries[id]
	if !ok {
		return nil
	}
	e.Attempts++
	e.NextAt, e.LastError, e.lease, e.dead = next, lastErr, time.Time{}, next.IsZero()
	return nil
}

// Backlog is how many entries wait for delivery and how many were given up.
func (m *Outbox) Backlog(context.Context) (waiting, dead int, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range m.entries {
		if e.dead {
			dead++
		} else {
			waiting++
		}
	}
	return waiting, dead, nil
}

// Pending is how many entries wait for delivery, given-up ones apart.
func (m *Outbox) Pending() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, e := range m.entries {
		if !e.dead {
			n++
		}
	}
	return n
}

var _ identity.Outbox = (*Outbox)(nil)
