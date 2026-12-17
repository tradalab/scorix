package memory

import (
	"context"
	"maps"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/tradalab/scorix/auth/identity"
)

// Notices is a NoticeStore in this process only.
type Notices struct {
	mu   sync.Mutex
	list []identity.Notice
}

// NewNotices is an empty Notices.
func NewNotices() *Notices { return &Notices{} }

var _ identity.NoticeStore = (*Notices)(nil)

func (m *Notices) AddNotice(_ context.Context, n identity.Notice) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if n.Dedup != "" && slices.ContainsFunc(m.list, func(o identity.Notice) bool { return o.UserID == n.UserID && o.Dedup == n.Dedup }) {
		return false, nil
	}
	n.Created, n.Data = time.UnixMicro(n.Created.UnixMicro()), maps.Clone(n.Data)
	m.list = append(m.list, n)
	return true, nil
}

func (m *Notices) UnreadNotices(_ context.Context, userID string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, x := range m.list {
		if x.UserID == userID && x.Read.IsZero() {
			n++
		}
	}
	return n, nil
}

func (m *Notices) Notices(_ context.Context, q identity.NoticeQuery) ([]identity.Notice, string, error) {
	pos, paged, err := q.After()
	if err != nil {
		return nil, "", err
	}
	m.mu.Lock()
	out := []identity.Notice{}
	for _, n := range m.list {
		if n.UserID == q.UserID && (!q.Unread || n.Read.IsZero()) && (!paged || pos.Before(identity.AuditRecord{At: n.Created, ID: n.ID})) {
			n.Data = maps.Clone(n.Data)
			out = append(out, n)
		}
	}
	m.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		return out[i].Position().Before(identity.AuditRecord{At: out[j].Created, ID: out[j].ID})
	})
	limit := q.PageLimit()
	if len(out) <= limit {
		return out, "", nil
	}
	out = out[:limit]
	return out, identity.NoticeCursor(out[limit-1]), nil
}

func (m *Notices) ReadNotices(_ context.Context, userID string, ids []string, at time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for i, o := range m.list {
		if o.UserID == userID && o.Read.IsZero() && (len(ids) == 0 || slices.Contains(ids, o.ID)) {
			m.list[i].Read = time.UnixMicro(at.UnixMicro())
			n++
		}
	}
	return n, nil
}

func (m *Notices) DeleteNotices(_ context.Context, userID string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := len(m.list)
	m.list = slices.DeleteFunc(m.list, func(o identity.Notice) bool { return o.UserID == userID })
	return n - len(m.list), nil
}

func (m *Notices) SweepNotices(_ context.Context, before time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := len(m.list)
	m.list = slices.DeleteFunc(m.list, func(o identity.Notice) bool { return o.Created.Before(before) })
	return n - len(m.list), nil
}
