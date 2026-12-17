// Package authzen is a kernel.Policy over an AuthZEN decision point; no clear yes is a denial.
//
// Deprecated: plug authz/authzen into an authz.Authorizer; this package calls it underneath.
package authzen

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/tradalab/scorix/authz/authzen"
	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
)

// Entity is authz/authzen.Entity.
type Entity = authzen.Entity

// Action is authz/authzen.Action.
type Action = authzen.Action

// Request is authz/authzen.Request: one AuthZEN evaluation, may Subject do Action on Resource.
type Request = authzen.Request

// Policy sends each permission check to Endpoint's /access/v1/evaluation and keeps the answer
// for TTL, 30 seconds when zero, keyed on the whole request.
type Policy struct {
	Endpoint string
	Client   *http.Client
	TTL      time.Duration
	Header   func(ctx context.Context, h http.Header)

	mu    sync.Mutex
	cache map[string]cached
	now   func() time.Time
}

type cached struct {
	allow   bool
	expires time.Time
}

// RequestOf is the evaluation Policy sends: the principal as subject, the permission as action,
// and the procedure as resource, with how the call came in as context.
func RequestOf(ctx context.Context, p kernel.Principal, permission string) Request {
	r := Request{
		Subject:  Entity{Type: string(p.Kind), ID: p.ID},
		Action:   Action{Name: permission},
		Resource: Entity{Type: "procedure", ID: kernel.ProcedureFrom(ctx)},
		Context:  map[string]any{},
	}
	if via := kernel.ViaFrom(ctx); via != "" {
		r.Context["via"] = string(via)
	}
	if info, ok := kernel.AuthInfoFrom(ctx); ok && info.Acr != "" {
		r.Context["acr"] = info.Acr
	}
	if act := kernel.ActFrom(ctx); len(act) > 0 {
		ids := make([]string, len(act))
		for i, a := range act {
			ids[i] = string(a.Kind) + ":" + a.ID
		}
		r.Context["act"] = ids
	}
	return r
}

func (p *Policy) Allow(ctx context.Context, who kernel.Principal, permission string) error {
	ok, err := p.Evaluate(ctx, RequestOf(ctx, who, permission))
	if err != nil {
		return fault.Wrap(fault.CodeDenied, fmt.Errorf("authzen: no decision, so denied: %w", err))
	}
	if !ok {
		return fault.Errorf(fault.CodeDenied, "%s may not %s", who.ID, permission)
	}
	return nil
}

// Evaluate asks for one decision; an error means there was none, which callers must treat as no.
func (p *Policy) Evaluate(ctx context.Context, r Request) (bool, error) {
	key, err := json.Marshal(r)
	if err != nil {
		return false, err
	}
	now := time.Now
	if p.now != nil {
		now = p.now
	}
	p.mu.Lock()
	if c, ok := p.cache[string(key)]; ok && now().Before(c.expires) {
		p.mu.Unlock()
		return c.allow, nil
	}
	p.mu.Unlock()
	e, err := authzen.New(authzen.Options{URL: p.Endpoint, HTTPClient: p.Client, HeaderFunc: p.Header})
	if err != nil {
		return false, err
	}
	d, err := e.Evaluate(ctx, r)
	if err != nil {
		return false, err
	}
	ttl := p.TTL
	if ttl <= 0 {
		ttl = 30 * time.Second
	}
	p.mu.Lock()
	if p.cache == nil || len(p.cache) > 10000 {
		p.cache = map[string]cached{}
	}
	p.cache[string(key)] = cached{d.Allow, now().Add(ttl)}
	p.mu.Unlock()
	return d.Allow, nil
}

// Evaluations asks for many decisions in one round trip, in the order of rs; it does not cache.
func (p *Policy) Evaluations(ctx context.Context, rs []Request) ([]bool, error) {
	e, err := authzen.New(authzen.Options{URL: p.Endpoint, HTTPClient: p.Client, HeaderFunc: p.Header})
	if err != nil {
		return nil, err
	}
	ds, err := e.Evaluations(ctx, rs)
	if err != nil {
		return nil, err
	}
	out := make([]bool, len(ds))
	for i, d := range ds {
		out[i] = d.Allow
	}
	return out, nil
}
