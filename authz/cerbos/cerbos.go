// Package cerbos is an authz.Engine that asks a Cerbos PDP over its HTTP API: CheckResources
// for decisions, PlanResources for a listing filter. An effect other than EFFECT_ALLOW or
// EFFECT_DENY, or a result that does not match what was asked, is an error.
package cerbos

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/authz/internal/remote"
	"github.com/tradalab/scorix/kernel"
)

// DefaultMaxBatch is how many resources Cerbos takes in one CheckResources call by default.
const DefaultMaxBatch = 50

const maxDepth = 32

// Options says where Cerbos is. MaxBatch caps resources per call (DefaultMaxBatch when zero);
// Global stands for the resource of a request that names none, global:global when zero.
type Options struct {
	URL        string
	HTTPClient *http.Client
	Header     http.Header
	HeaderFunc func(ctx context.Context, h http.Header)
	Token      string
	MaxBatch   int
	Global     authz.Entity
}

// Engine is an authz.Engine, Batcher and Planner over one Cerbos PDP. The principal's roles
// are the subject's "roles" property, or its type when it has none; its other properties and
// the request context, under "context", are its attr.
type Engine struct {
	c remote.Client
	o Options
}

var (
	_ authz.Engine  = (*Engine)(nil)
	_ authz.Batcher = (*Engine)(nil)
	_ authz.Planner = (*Engine)(nil)
)

// New is an Engine; o.URL is required.
func New(o Options) (*Engine, error) {
	c, err := remote.New("cerbos", o.URL)
	if err != nil {
		return nil, err
	}
	c.HTTP, c.Header, c.HeaderFunc, c.Token = o.HTTPClient, o.Header, o.HeaderFunc, o.Token
	if o.MaxBatch <= 0 {
		o.MaxBatch = DefaultMaxBatch
	}
	if o.Global.Type == "" {
		o.Global = authz.Entity{Type: "global", ID: "global"}
	}
	return &Engine{c: c, o: o}, nil
}

type principal struct {
	ID    string         `json:"id"`
	Roles []string       `json:"roles"`
	Attr  map[string]any `json:"attr,omitempty"`
}

type resource struct {
	Kind string         `json:"kind"`
	ID   string         `json:"id,omitempty"`
	Attr map[string]any `json:"attr,omitempty"`
}

type entry struct {
	Resource resource `json:"resource"`
	Actions  []string `json:"actions"`
}

func principalOf(s authz.Entity, ctx map[string]any) (principal, error) {
	if s.ID == "" {
		return principal{}, errors.New("cerbos: a principal needs an id")
	}
	p := principal{ID: s.ID, Attr: map[string]any{}}
	for k, v := range s.Properties {
		if k != "roles" {
			p.Attr[k] = v
		}
	}
	switch roles := s.Properties["roles"].(type) {
	case []string:
		p.Roles = append(p.Roles, roles...)
	case []any:
		for _, r := range roles {
			name, ok := r.(string)
			if !ok {
				return principal{}, fmt.Errorf("cerbos: role %v is not a string", r)
			}
			p.Roles = append(p.Roles, name)
		}
	case nil:
	default:
		return principal{}, fmt.Errorf("cerbos: roles %T is not a list of strings", roles)
	}
	if len(p.Roles) == 0 {
		p.Roles = []string{s.Type}
	}
	if len(ctx) > 0 {
		p.Attr["context"] = ctx
	}
	if len(p.Attr) == 0 {
		p.Attr = nil
	}
	return p, nil
}

func (e *Engine) resourceOf(r authz.Entity) resource {
	if r.Type == "" {
		r = e.o.Global
	}
	return resource{Kind: r.Type, ID: r.ID, Attr: r.Properties}
}

func (e *Engine) Check(ctx context.Context, r authz.Request) (authz.Decision, error) {
	ds, err := e.CheckMany(ctx, []authz.Request{r})
	if err != nil {
		return authz.Decision{}, err
	}
	return ds[0], nil
}

// CheckMany sends one CheckResources call per run of requests sharing a principal, at most
// MaxBatch resources each.
func (e *Engine) CheckMany(ctx context.Context, rs []authz.Request) ([]authz.Decision, error) {
	out := make([]authz.Decision, len(rs))
	type group struct {
		p   principal
		idx []int
	}
	var groups []*group
	byKey := map[string]*group{}
	for i, r := range rs {
		p, err := principalOf(r.Subject, r.Context)
		if err != nil {
			return nil, err
		}
		key, err := json.Marshal(p)
		if err != nil {
			return nil, fmt.Errorf("cerbos: %w", err)
		}
		g := byKey[string(key)]
		if g == nil || len(g.idx) >= e.o.MaxBatch {
			g = &group{p: p}
			byKey[string(key)] = g
			groups = append(groups, g)
		}
		g.idx = append(g.idx, i)
	}
	for _, g := range groups {
		entries := make([]entry, len(g.idx))
		for j, i := range g.idx {
			entries[j] = entry{Resource: e.resourceOf(rs[i].Resource), Actions: []string{rs[i].Action}}
		}
		var res struct {
			Results []struct {
				Resource struct {
					ID   string `json:"id"`
					Kind string `json:"kind"`
				} `json:"resource"`
				Actions map[string]string `json:"actions"`
			} `json:"results"`
		}
		body := map[string]any{"principal": g.p, "resources": entries}
		if err := e.c.Do(ctx, http.MethodPost, e.c.Base+"/api/check/resources", body, "", &res); err != nil {
			return nil, err
		}
		if len(res.Results) != len(entries) {
			return nil, fmt.Errorf("cerbos: asked about %d resources, answered %d", len(entries), len(res.Results))
		}
		for j, i := range g.idx {
			got, want := res.Results[j], entries[j]
			if got.Resource.Kind != want.Resource.Kind || got.Resource.ID != want.Resource.ID {
				return nil, fmt.Errorf("cerbos: result %d is for %s:%s, asked %s:%s", j, got.Resource.Kind, got.Resource.ID, want.Resource.Kind, want.Resource.ID)
			}
			switch effect := got.Actions[rs[i].Action]; effect {
			case "EFFECT_ALLOW":
				out[i] = authz.Decision{Allow: true}
			case "EFFECT_DENY":
				out[i] = authz.Decision{}
			default:
				return nil, fmt.Errorf("cerbos: action %s on %s:%s has effect %q", rs[i].Action, want.Resource.Kind, want.Resource.ID, effect)
			}
		}
	}
	return out, nil
}

type operand struct {
	Value      json.RawMessage `json:"value"`
	Variable   string          `json:"variable"`
	Expression *expression     `json:"expression"`
}

type expression struct {
	Operator string    `json:"operator"`
	Operands []operand `json:"operands"`
}

// Plan asks PlanResources for action on resources of typ. A condition on request.resource.id
// or request.resource.attr.<name> with eq, ne, in, and, or or not becomes a kernel.Cond on id
// or <name>; any other condition is a check filter.
func (e *Engine) Plan(ctx context.Context, subject authz.Entity, action, typ string) (kernel.Filter, error) {
	p, err := principalOf(subject, authz.CallContext(ctx))
	if err != nil {
		return kernel.Filter{}, err
	}
	body := map[string]any{"action": action, "resource": resource{Kind: typ}, "principal": p}
	var res struct {
		Filter *struct {
			Kind      string   `json:"kind"`
			Condition *operand `json:"condition"`
		} `json:"filter"`
	}
	if err := e.c.Do(ctx, http.MethodPost, e.c.Base+"/api/plan/resources", body, "", &res); err != nil {
		return kernel.Filter{}, err
	}
	if res.Filter == nil {
		return kernel.Filter{}, errors.New("cerbos: the plan has no filter")
	}
	switch res.Filter.Kind {
	case "KIND_ALWAYS_ALLOWED":
		return kernel.Filter{Kind: kernel.FilterAlways}, nil
	case "KIND_ALWAYS_DENIED":
		return kernel.Filter{Kind: kernel.FilterNever}, nil
	case "KIND_CONDITIONAL":
	default:
		return kernel.Filter{}, fmt.Errorf("cerbos: plan filter kind %q", res.Filter.Kind)
	}
	if res.Filter.Condition == nil {
		return kernel.Filter{}, errors.New("cerbos: a conditional plan without a condition")
	}
	c, err := condition(*res.Filter.Condition, 0)
	if errors.Is(err, remote.ErrUnsupported) {
		return kernel.Filter{Kind: kernel.FilterCheck}, nil
	}
	if err != nil {
		return kernel.Filter{}, err
	}
	return kernel.Filter{Kind: kernel.FilterCond, Cond: &c}, nil
}

func condition(o operand, depth int) (kernel.Cond, error) {
	if depth > maxDepth {
		return kernel.Cond{}, fmt.Errorf("%w: nested over %d levels", remote.ErrUnsupported, maxDepth)
	}
	if o.Expression == nil {
		return kernel.Cond{}, fmt.Errorf("%w: a condition that is not an expression", remote.ErrUnsupported)
	}
	x := o.Expression
	switch x.Operator {
	case "and", "or", "not":
		if len(x.Operands) == 0 || (x.Operator == "not" && len(x.Operands) != 1) {
			return kernel.Cond{}, fmt.Errorf("cerbos: %s with %d operands", x.Operator, len(x.Operands))
		}
		args := make([]kernel.Cond, len(x.Operands))
		for i, a := range x.Operands {
			c, err := condition(a, depth+1)
			if err != nil {
				return kernel.Cond{}, err
			}
			args[i] = c
		}
		return kernel.Cond{Op: kernel.CondOp(x.Operator), Args: args}, nil
	case "eq", "ne", "in":
		if len(x.Operands) != 2 {
			return kernel.Cond{}, fmt.Errorf("cerbos: %s with %d operands", x.Operator, len(x.Operands))
		}
		attrSide, valueSide := x.Operands[0], x.Operands[1]
		if attrSide.Variable == "" && x.Operator != "in" {
			attrSide, valueSide = valueSide, attrSide
		}
		attr, err := attribute(attrSide.Variable)
		if err != nil {
			return kernel.Cond{}, err
		}
		if valueSide.Value == nil {
			return kernel.Cond{}, fmt.Errorf("%w: %s against a non-value", remote.ErrUnsupported, x.Operator)
		}
		var v any
		if err := remote.Decode(string(valueSide.Value), &v); err != nil {
			return kernel.Cond{}, fmt.Errorf("cerbos: a plan value: %w", err)
		}
		if x.Operator == "in" {
			list, ok := v.([]any)
			if !ok {
				return kernel.Cond{}, fmt.Errorf("%w: in against a non-list", remote.ErrUnsupported)
			}
			vs, err := remote.Scalars(list)
			if err != nil {
				return kernel.Cond{}, err
			}
			return kernel.Cond{Op: kernel.CondIn, Attr: attr, Values: vs}, nil
		}
		s, err := remote.Scalar(v)
		if err != nil {
			return kernel.Cond{}, err
		}
		return kernel.Cond{Op: kernel.CondOp(x.Operator), Attr: attr, Value: s}, nil
	}
	return kernel.Cond{}, fmt.Errorf("%w: operator %q", remote.ErrUnsupported, x.Operator)
}

func attribute(variable string) (string, error) {
	if variable == "request.resource.id" {
		return "id", nil
	}
	if name, ok := strings.CutPrefix(variable, "request.resource.attr."); ok && name != "" && !strings.Contains(name, ".") {
		return name, nil
	}
	return "", fmt.Errorf("%w: variable %q is not a resource attribute", remote.ErrUnsupported, variable)
}
