package local

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/authz"
)

// Any is the resource id of a grant on every resource of its type.
const Any = "*"

// Subject is a user or a team a grant names.
type Subject struct {
	Kind identity.SubjectKind
	ID   string
}

// Grant gives Role to a subject on one resource, or on every resource of ResourceType when
// ResourceID is Any, until Expires when it is set.
type Grant struct {
	SubjectKind  identity.SubjectKind
	SubjectID    string
	ResourceType string
	ResourceID   string
	Role         string
	CreatedBy    string
	Created      time.Time
	Expires      time.Time
}

func (g Grant) live(now time.Time) bool { return g.Expires.IsZero() || now.Before(g.Expires) }

// GrantQuery picks a page of grants; an empty field matches any value. Cursor is a previous
// ListGrants' next cursor; Limit 0 is 100 and is capped at 1000.
type GrantQuery struct {
	SubjectKind  identity.SubjectKind
	SubjectID    string
	ResourceType string
	ResourceID   string
	Role         string
	Cursor       string
	Limit        int
}

// ErrBadCursor is a GrantQuery.Cursor that no ListGrants returned.
var ErrBadCursor = errors.New("authz/local: the grant cursor is not valid")

// Relations keeps resource grants and which resource sits in which. Grants returns the live
// grants of subjects on any of on, Any matching every id, nil on all; PutGrant sets the expiry.
// Children of an entity whose ID is Any are the children of every resource of that type.
type Relations interface {
	Grants(ctx context.Context, subjects []Subject, on []authz.Entity) ([]Grant, error)
	Parents(ctx context.Context, rs []authz.Entity) ([]authz.Entity, error)
	Children(ctx context.Context, rs []authz.Entity) ([]authz.Entity, error)
	PutGrant(ctx context.Context, g Grant) error
	DeleteGrant(ctx context.Context, g Grant) error
	ListGrants(ctx context.Context, q GrantQuery) ([]Grant, string, error)
	SetParent(ctx context.Context, child, parent authz.Entity) error
	DeleteParent(ctx context.Context, child, parent authz.Entity) error
}

func (q GrantQuery) limit() int {
	switch {
	case q.Limit <= 0:
		return 100
	case q.Limit > 1000:
		return 1000
	}
	return q.Limit
}

type grantKey struct {
	SubjectKind  identity.SubjectKind `json:"k"`
	SubjectID    string               `json:"s"`
	ResourceType string               `json:"t"`
	ResourceID   string               `json:"i"`
	Role         string               `json:"r"`
}

func keyOf(g Grant) grantKey {
	return grantKey{g.SubjectKind, g.SubjectID, g.ResourceType, g.ResourceID, g.Role}
}

func (k grantKey) less(o grantKey) bool {
	a := []string{string(k.SubjectKind), k.SubjectID, k.ResourceType, k.ResourceID, k.Role}
	b := []string{string(o.SubjectKind), o.SubjectID, o.ResourceType, o.ResourceID, o.Role}
	return slices.Compare(a, b) < 0
}

func cursorOf(g Grant) string {
	b, _ := json.Marshal(keyOf(g))
	return base64.RawURLEncoding.EncodeToString(b)
}

func (q GrantQuery) after() (*grantKey, error) {
	if q.Cursor == "" {
		return nil, nil
	}
	b, err := base64.RawURLEncoding.DecodeString(q.Cursor)
	if err != nil {
		return nil, ErrBadCursor
	}
	var k grantKey
	if err := json.Unmarshal(b, &k); err != nil {
		return nil, ErrBadCursor
	}
	return &k, nil
}

func (q GrantQuery) matches(g Grant) bool {
	return (q.SubjectKind == "" || q.SubjectKind == g.SubjectKind) && (q.SubjectID == "" || q.SubjectID == g.SubjectID) &&
		(q.ResourceType == "" || q.ResourceType == g.ResourceType) && (q.ResourceID == "" || q.ResourceID == g.ResourceID) &&
		(q.Role == "" || q.Role == g.Role)
}

type ref struct{ typ, id string }

func refOf(e authz.Entity) ref { return ref{e.Type, e.ID} }

func (r ref) entity() authz.Entity { return authz.Entity{Type: r.typ, ID: r.id} }

type edge struct{ child, parent ref }

func refs(es []authz.Entity) map[ref]bool {
	out := make(map[ref]bool, len(es))
	for _, e := range es {
		out[refOf(e)] = true
	}
	return out
}

// MemoryRelations is Relations in this process only. Now is the clock expiries are read
// against, time.Now when nil.
type MemoryRelations struct {
	Now func() time.Time

	mu     sync.Mutex
	grants map[grantKey]Grant
	edges  map[edge]bool
}

func (m *MemoryRelations) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

// NewMemoryRelations is an empty MemoryRelations.
func NewMemoryRelations() *MemoryRelations {
	return &MemoryRelations{grants: map[grantKey]Grant{}, edges: map[edge]bool{}}
}

var _ Relations = (*MemoryRelations)(nil)

func (m *MemoryRelations) Grants(_ context.Context, subjects []Subject, on []authz.Entity) ([]Grant, error) {
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Grant
	for _, g := range m.grants {
		if !g.live(now) || !slices.Contains(subjects, Subject{g.SubjectKind, g.SubjectID}) {
			continue
		}
		if on != nil && !slices.ContainsFunc(on, func(e authz.Entity) bool {
			return e.Type == g.ResourceType && (g.ResourceID == Any || g.ResourceID == e.ID)
		}) {
			continue
		}
		out = append(out, g)
	}
	return out, nil
}

func (m *MemoryRelations) Parents(_ context.Context, rs []authz.Entity) ([]authz.Entity, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	want, seen := refs(rs), map[ref]bool{}
	var out []authz.Entity
	for e := range m.edges {
		if want[e.child] && !seen[e.parent] {
			seen[e.parent] = true
			out = append(out, e.parent.entity())
		}
	}
	return out, nil
}

func (m *MemoryRelations) Children(_ context.Context, rs []authz.Entity) ([]authz.Entity, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	want, seen := refs(rs), map[ref]bool{}
	var out []authz.Entity
	for e := range m.edges {
		under := want[e.parent] || want[ref{e.parent.typ, Any}]
		if under && !seen[e.child] {
			seen[e.child] = true
			out = append(out, e.child.entity())
		}
	}
	return out, nil
}

func (m *MemoryRelations) PutGrant(_ context.Context, g Grant) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.grants[keyOf(g)] = g
	return nil
}

// SweepExpired deletes the grants whose expiry is at or before now.
func (m *MemoryRelations) SweepExpired(_ context.Context, now time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for k, g := range m.grants {
		if !g.live(now) {
			delete(m.grants, k)
			n++
		}
	}
	return n, nil
}

func (m *MemoryRelations) DeleteGrant(_ context.Context, g Grant) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.grants, keyOf(g))
	return nil
}

func (m *MemoryRelations) ListGrants(_ context.Context, q GrantQuery) ([]Grant, string, error) {
	after, err := q.after()
	if err != nil {
		return nil, "", err
	}
	now := m.now()
	m.mu.Lock()
	out := []Grant{}
	for k, g := range m.grants {
		if g.live(now) && q.matches(g) && (after == nil || after.less(k)) {
			out = append(out, g)
		}
	}
	m.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return keyOf(out[i]).less(keyOf(out[j])) })
	if limit := q.limit(); len(out) > limit {
		out = out[:limit]
		return out, cursorOf(out[limit-1]), nil
	}
	return out, "", nil
}

func (m *MemoryRelations) SetParent(_ context.Context, child, parent authz.Entity) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.edges[edge{refOf(child), refOf(parent)}] = true
	return nil
}

func (m *MemoryRelations) DeleteParent(_ context.Context, child, parent authz.Entity) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.edges, edge{refOf(child), refOf(parent)})
	return nil
}
