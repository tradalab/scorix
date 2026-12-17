// Package casbin is an authz.Engine on an in-process Casbin enforcer. A request is enforced as
// (sub, obj, act) with sub and obj written <type>:<id>; the Writer and List expect the policy
// shape of testdata/model.conf, where a p row is a tuple (sub, obj, role).
package casbin

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"

	cb "github.com/casbin/casbin/v3"

	"github.com/tradalab/scorix/authz"
)

// MaxListed is the most resources List gathers for one subject before it pages them.
const MaxListed = 10000

const maxDepth = 10

// Options holds the enforcer the Engine decides with; the Engine serialises its own reads and
// writes, so change the enforcer elsewhere only through the Engine's Writer.
type Options struct {
	Enforcer *cb.Enforcer
}

// Engine is an authz.Engine, Batcher, Lister and Writer over one Casbin enforcer.
type Engine struct {
	mu sync.RWMutex
	e  *cb.Enforcer
}

var (
	_ authz.Engine    = (*Engine)(nil)
	_ authz.Batcher   = (*Engine)(nil)
	_ authz.Lister    = (*Engine)(nil)
	_ authz.Writer    = (*Engine)(nil)
	_ authz.Hierarchy = (*Engine)(nil)
)

// New is an Engine on o.Enforcer, which is required.
func New(o Options) (*Engine, error) {
	if o.Enforcer == nil {
		return nil, errors.New("casbin: Options.Enforcer is nil")
	}
	return &Engine{e: o.Enforcer}, nil
}

// NewFromFiles is an Engine on a model file and a CSV policy file; grants stay in memory.
func NewFromFiles(model, policy string) (*Engine, error) {
	e, err := cb.NewEnforcer(model, policy)
	if err != nil {
		return nil, fmt.Errorf("casbin: %w", err)
	}
	return New(Options{Enforcer: e})
}

func name(e authz.Entity, fallback string) string {
	t := e.Type
	if t == "" {
		t = fallback
	}
	return t + ":" + e.ID
}

func entity(s string) authz.Entity {
	t, id, _ := strings.Cut(s, ":")
	return authz.Entity{Type: t, ID: id}
}

func decision(allow bool) authz.Decision {
	if allow {
		return authz.Decision{Allow: true, Reason: "casbin"}
	}
	return authz.Decision{}
}

func (e *Engine) Check(ctx context.Context, r authz.Request) (authz.Decision, error) {
	if err := ctx.Err(); err != nil {
		return authz.Decision{}, err
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	ok, err := e.e.Enforce(name(r.Subject, "user"), name(r.Resource, ""), r.Action)
	if err != nil {
		return authz.Decision{}, fmt.Errorf("casbin: %w", err)
	}
	return decision(ok), nil
}

func (e *Engine) CheckMany(ctx context.Context, rs []authz.Request) ([]authz.Decision, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	reqs := make([][]any, len(rs))
	for i, r := range rs {
		reqs[i] = []any{name(r.Subject, "user"), name(r.Resource, ""), r.Action}
	}
	e.mu.RLock()
	oks, err := e.e.BatchEnforce(reqs)
	e.mu.RUnlock()
	if err != nil {
		return nil, fmt.Errorf("casbin: %w", err)
	}
	if len(oks) != len(rs) {
		return nil, fmt.Errorf("casbin: %d answers to %d requests", len(oks), len(rs))
	}
	out := make([]authz.Decision, len(oks))
	for i, ok := range oks {
		out[i] = decision(ok)
	}
	return out, nil
}

// List gathers the objects the subject's implicit policy rows name and their descendants
// through g2, keeps those of typ the enforcer allows, and pages them by id.
func (e *Engine) List(ctx context.Context, subject authz.Entity, action, typ string, page authz.Page) ([]string, authz.Page, error) {
	if err := ctx.Err(); err != nil {
		return nil, authz.Page{}, err
	}
	e.mu.RLock()
	ids, err := e.visible(name(subject, "user"), action, typ)
	e.mu.RUnlock()
	if err != nil {
		return nil, authz.Page{}, fmt.Errorf("casbin: %w", err)
	}
	if page.Token != "" {
		i, _ := slices.BinarySearch(ids, page.Token)
		for i < len(ids) && ids[i] <= page.Token {
			i++
		}
		ids = ids[i:]
	}
	if page.Limit <= 0 || len(ids) <= page.Limit {
		return ids, authz.Page{}, nil
	}
	ids = ids[:page.Limit]
	return ids, authz.Page{Token: ids[len(ids)-1], Limit: page.Limit}, nil
}

func (e *Engine) visible(sub, action, typ string) ([]string, error) {
	rows, err := e.e.GetImplicitPermissionsForUser(sub)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var frontier []string
	for _, row := range rows {
		if len(row) > 1 && !seen[row[1]] {
			seen[row[1]] = true
			frontier = append(frontier, row[1])
		}
	}
	_, hasParents := e.e.GetModel()["g"]["g2"]
	for depth := 0; hasParents && depth < maxDepth && len(frontier) > 0; depth++ {
		var next []string
		for _, parent := range frontier {
			children, err := e.e.GetFilteredNamedGroupingPolicy("g2", 1, parent)
			if err != nil {
				return nil, err
			}
			for _, c := range children {
				if !seen[c[0]] {
					seen[c[0]] = true
					next = append(next, c[0])
				}
			}
		}
		frontier = next
	}
	var ids []string
	for obj := range seen {
		t, id, ok := strings.Cut(obj, ":")
		if !ok || t != typ {
			continue
		}
		allowed, err := e.e.Enforce(sub, obj, action)
		if err != nil {
			return nil, err
		}
		if allowed {
			ids = append(ids, id)
		}
		if len(ids) >= MaxListed {
			return nil, fmt.Errorf("more than %d %s resources to list", MaxListed, typ)
		}
	}
	slices.Sort(ids)
	return ids, nil
}

func row(t authz.Tuple) []any {
	return []any{name(t.Subject, "user"), name(t.Resource, ""), t.Relation}
}

// Grant adds the policy row (sub, obj, role) and saves it through the enforcer's adapter.
func (e *Engine) Grant(ctx context.Context, t authz.Tuple) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !t.Expires.IsZero() {
		return fmt.Errorf("casbin: %w: a policy row has no expiry", authz.ErrNoExpiry)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, err := e.e.AddPolicy(row(t)...); err != nil {
		return fmt.Errorf("casbin: %w", err)
	}
	return nil
}

// Revoke removes the policy row (sub, obj, role); revoking a missing row is no error.
func (e *Engine) Revoke(ctx context.Context, t authz.Tuple) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, err := e.e.RemovePolicy(row(t)...); err != nil {
		return fmt.Errorf("casbin: %w", err)
	}
	return nil
}

// Tuples pages the policy rows q matches; the token is an offset into them.
func (e *Engine) Tuples(ctx context.Context, q authz.TupleQuery) ([]authz.Tuple, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	var sub, obj string
	if q.Subject.ID != "" {
		sub = name(q.Subject, "user")
	}
	if q.Resource.ID != "" {
		obj = name(q.Resource, "")
	}
	e.mu.RLock()
	rows, err := e.e.GetFilteredPolicy(0, sub, obj, q.Relation)
	e.mu.RUnlock()
	if err != nil {
		return nil, "", fmt.Errorf("casbin: %w", err)
	}
	var out []authz.Tuple
	for _, r := range rows {
		if len(r) < 3 {
			continue
		}
		res := entity(r[1])
		if q.Resource.Type != "" && q.Resource.ID == "" && res.Type != q.Resource.Type {
			continue
		}
		subj := entity(r[0])
		if q.Subject.Type != "" && q.Subject.ID == "" && subj.Type != q.Subject.Type {
			continue
		}
		out = append(out, authz.Tuple{Subject: subj, Relation: r[2], Resource: res})
	}
	start := 0
	if q.Page.Token != "" {
		n, err := strconv.Atoi(q.Page.Token)
		if err != nil || n < 0 {
			return nil, "", fmt.Errorf("casbin: page token %q is not an offset", q.Page.Token)
		}
		start = min(n, len(out))
	}
	out = out[start:]
	if q.Page.Limit <= 0 || len(out) <= q.Page.Limit {
		return out, "", nil
	}
	return out[:q.Page.Limit], strconv.Itoa(start + q.Page.Limit), nil
}

var errNoParents = errors.New("casbin: the model has no g2 role definition to link a resource to its parent")

func (e *Engine) parents() error {
	if _, ok := e.e.GetModel()["g"]["g2"]; !ok {
		return errNoParents
	}
	return nil
}

// SetParent adds the g2 row (child, parent) and saves it through the enforcer's adapter.
func (e *Engine) SetParent(ctx context.Context, child, parent authz.Entity) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.parents(); err != nil {
		return err
	}
	if _, err := e.e.AddNamedGroupingPolicy("g2", name(child, ""), name(parent, "")); err != nil {
		return fmt.Errorf("casbin: %w", err)
	}
	return nil
}

func (e *Engine) DeleteParent(ctx context.Context, child, parent authz.Entity) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.parents(); err != nil {
		return err
	}
	if _, err := e.e.RemoveNamedGroupingPolicy("g2", name(child, ""), name(parent, "")); err != nil {
		return fmt.Errorf("casbin: %w", err)
	}
	return nil
}

func (e *Engine) Parents(ctx context.Context, child authz.Entity) ([]authz.Entity, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	if err := e.parents(); err != nil {
		return nil, err
	}
	rows, err := e.e.GetFilteredNamedGroupingPolicy("g2", 0, name(child, ""))
	if err != nil {
		return nil, fmt.Errorf("casbin: %w", err)
	}
	out := make([]authz.Entity, 0, len(rows))
	for _, r := range rows {
		if len(r) > 1 {
			out = append(out, entity(r[1]))
		}
	}
	return out, nil
}
