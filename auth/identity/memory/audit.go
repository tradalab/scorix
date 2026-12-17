package memory

import (
	"github.com/tradalab/scorix/auth/identity"

	"context"
	"slices"
	"sort"
	"sync"
	"time"
)

// Audit is an AuditStore in this process only.
type Audit struct {
	mu      sync.Mutex
	records []identity.AuditRecord
}

// NewAudit is an empty Audit.
func NewAudit() *Audit { return &Audit{} }

var _ identity.AuditStore = (*Audit)(nil)

func (m *Audit) Append(_ context.Context, r identity.AuditRecord) error {
	r.At = time.UnixMicro(r.At.UnixMicro())
	r.Act = slices.Clone(r.Act)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.records = append(m.records, r)
	return nil
}

func (m *Audit) List(_ context.Context, q identity.AuditQuery) ([]identity.AuditRecord, string, error) {
	pos, paged, err := q.After()
	if err != nil {
		return nil, "", err
	}
	m.mu.Lock()
	out := []identity.AuditRecord{}
	for _, r := range m.records {
		if q.Matches(r) && (!paged || pos.Before(r)) {
			r.Act = slices.Clone(r.Act)
			out = append(out, r)
		}
	}
	m.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return identity.AuditPosition{At: out[i].At, ID: out[i].ID}.Before(out[j]) })
	limit := q.PageLimit()
	if len(out) <= limit {
		return out, "", nil
	}
	out = out[:limit]
	return out, identity.AuditCursor(out[limit-1]), nil
}

func (m *Audit) Sweep(_ context.Context, before time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := len(m.records)
	m.records = slices.DeleteFunc(m.records, func(r identity.AuditRecord) bool { return r.At.Before(before) })
	return n - len(m.records), nil
}
