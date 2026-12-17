// Package cedar is an authz.Engine that evaluates Cedar policies in process with cedar-go.
// The principal is User::"<id>", the action Action::"<name>" and the resource <Type>::"<id>";
// the subject's roles and teams properties become its Role and Team parents.
package cedar

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"time"

	cedargo "github.com/cedar-policy/cedar-go"

	"github.com/tradalab/scorix/authz"
)

// EntitiesFunc returns the entities a request is decided against, such as the resource with
// its role attributes and its ancestors; the principal may be left out.
type EntitiesFunc func(ctx context.Context, r authz.Request) (cedargo.EntityMap, error)

// Options holds the policies, as Cedar text in Policies or parsed in PolicySet, and where the
// entities come from. A nil Entities decides with only the principal the request describes.
// Global stands for the resource of a request that names none, global::"global" when zero.
type Options struct {
	Policies  []byte
	PolicySet *cedargo.PolicySet
	Entities  EntitiesFunc
	Global    authz.Entity
}

// Engine is an authz.Engine and Batcher; a Decision names the permit by its @id. Any policy
// that fails to evaluate turns the decision into a denial, so an erroring forbid denies.
type Engine struct {
	ps       *cedargo.PolicySet
	entities EntitiesFunc
	global   authz.Entity
}

var (
	_ authz.Engine  = (*Engine)(nil)
	_ authz.Batcher = (*Engine)(nil)
)

// New is an Engine; exactly one of o.Policies and o.PolicySet is required.
func New(o Options) (*Engine, error) {
	ps := o.PolicySet
	switch {
	case ps != nil && o.Policies != nil:
		return nil, errors.New("cedar: set Options.Policies or Options.PolicySet, not both")
	case ps == nil && o.Policies == nil:
		return nil, errors.New("cedar: Options has no policies")
	case ps == nil:
		var err error
		if ps, err = cedargo.NewPolicySetFromBytes("policies.cedar", o.Policies); err != nil {
			return nil, fmt.Errorf("cedar: %w", err)
		}
	}
	if o.Global.Type == "" {
		o.Global = authz.Entity{Type: "global", ID: "global"}
	}
	return &Engine{ps: ps, entities: o.Entities, global: o.Global}, nil
}

var principalTypes = map[string]string{"": "User", "user": "User", "team": "Team", "service": "Service"}

func uid(typ, id string) (cedargo.EntityUID, error) {
	t, err := cedargo.NewEntityType(typ)
	if err != nil {
		return cedargo.EntityUID{}, fmt.Errorf("cedar: %w", err)
	}
	return cedargo.NewEntityUID(t, cedargo.String(id)), nil
}

func principalUID(e authz.Entity) (cedargo.EntityUID, error) {
	t, ok := principalTypes[e.Type]
	if !ok {
		t = e.Type
	}
	return uid(t, e.ID)
}

func (e *Engine) Check(ctx context.Context, r authz.Request) (authz.Decision, error) {
	if err := ctx.Err(); err != nil {
		return authz.Decision{}, err
	}
	req, entities, err := e.request(ctx, r)
	if err != nil {
		return authz.Decision{}, err
	}
	d, diag := cedargo.Authorize(e.ps, entities, req)
	explained := map[string]any{}
	if len(diag.Reasons) > 0 {
		ids := make([]string, len(diag.Reasons))
		for i, r := range diag.Reasons {
			ids[i] = string(r.PolicyID)
		}
		explained["reasons"] = ids
	}
	if len(diag.Errors) > 0 {
		msgs := make([]string, len(diag.Errors))
		for i, er := range diag.Errors {
			msgs[i] = string(er.PolicyID) + ": " + er.Message
		}
		explained["errors"] = msgs
		return authz.Decision{Reason: "cedar_error: " + diag.Errors[0].Message, Context: explained}, nil
	}
	if d != cedargo.Allow {
		return authz.Decision{Context: explained}, nil
	}
	reason := "cedar"
	if len(diag.Reasons) > 0 {
		id := diag.Reasons[0].PolicyID
		reason = string(id)
		if p := e.ps.Get(id); p != nil {
			if named, ok := p.Annotations()["id"]; ok {
				reason = string(named)
			}
		}
	}
	return authz.Decision{Allow: true, Reason: reason, Context: explained}, nil
}

func (e *Engine) CheckMany(ctx context.Context, rs []authz.Request) ([]authz.Decision, error) {
	out := make([]authz.Decision, len(rs))
	for i, r := range rs {
		d, err := e.Check(ctx, r)
		if err != nil {
			return nil, err
		}
		out[i] = d
	}
	return out, nil
}

func (e *Engine) request(ctx context.Context, r authz.Request) (cedargo.Request, cedargo.EntityGetter, error) {
	if r.Resource.Type == "" {
		r.Resource = e.global
	}
	p, err := principalUID(r.Subject)
	if err != nil {
		return cedargo.Request{}, nil, err
	}
	action, err := uid("Action", r.Action)
	if err != nil {
		return cedargo.Request{}, nil, err
	}
	res, err := uid(r.Resource.Type, r.Resource.ID)
	if err != nil {
		return cedargo.Request{}, nil, err
	}
	reqCtx, err := record(r.Context)
	if err != nil {
		return cedargo.Request{}, nil, fmt.Errorf("cedar: context: %w", err)
	}
	var known cedargo.EntityMap
	if e.entities != nil {
		if known, err = e.entities(ctx, r); err != nil {
			return cedargo.Request{}, nil, fmt.Errorf("cedar: entities: %w", err)
		}
	}
	principal, err := subject(p, r.Subject, known)
	if err != nil {
		return cedargo.Request{}, nil, err
	}
	g := overlay{known: known, principal: principal}
	if _, ok := known.Get(res); !ok && len(r.Resource.Properties) > 0 {
		attrs, err := record(r.Resource.Properties)
		if err != nil {
			return cedargo.Request{}, nil, fmt.Errorf("cedar: resource properties: %w", err)
		}
		g.resource = &cedargo.Entity{UID: res, Attributes: attrs}
	}
	return cedargo.Request{Principal: p, Action: action, Resource: res, Context: reqCtx}, g, nil
}

func subject(p cedargo.EntityUID, s authz.Entity, known cedargo.EntityMap) (cedargo.Entity, error) {
	ent, _ := known.Get(p)
	ent.UID = p
	parents := ent.Parents.Slice()
	attrs := cedargo.RecordMap{}
	for k, v := range ent.Attributes.All() {
		attrs[k] = v
	}
	for k, v := range s.Properties {
		var typ string
		switch k {
		case "roles":
			typ = "Role"
		case "teams":
			typ = "Team"
		}
		if typ == "" {
			if _, ok := attrs[cedargo.String(k)]; ok {
				continue
			}
			cv, err := value(v)
			if err != nil {
				return cedargo.Entity{}, fmt.Errorf("cedar: subject property %s: %w", k, err)
			}
			if cv != nil {
				attrs[cedargo.String(k)] = cv
			}
			continue
		}
		names, err := strs(v)
		if err != nil {
			return cedargo.Entity{}, fmt.Errorf("cedar: subject property %s: %w", k, err)
		}
		for _, n := range names {
			u, err := uid(typ, n)
			if err != nil {
				return cedargo.Entity{}, err
			}
			parents = append(parents, u)
		}
	}
	ent.Parents = cedargo.NewEntityUIDSet(parents...)
	ent.Attributes = cedargo.NewRecord(attrs)
	return ent, nil
}

type overlay struct {
	known     cedargo.EntityMap
	principal cedargo.Entity
	resource  *cedargo.Entity
}

func (o overlay) Get(u cedargo.EntityUID) (cedargo.Entity, bool) {
	if u == o.principal.UID {
		return o.principal, true
	}
	if o.resource != nil && u == o.resource.UID {
		return *o.resource, true
	}
	return o.known.Get(u)
}

func strs(v any) ([]string, error) {
	switch v := v.(type) {
	case nil:
		return nil, nil
	case string:
		return []string{v}, nil
	case []string:
		return v, nil
	case []any:
		out := make([]string, 0, len(v))
		for _, x := range v {
			s, ok := x.(string)
			if !ok {
				return nil, fmt.Errorf("want strings, got %T", x)
			}
			out = append(out, s)
		}
		return out, nil
	}
	return nil, fmt.Errorf("want strings, got %T", v)
}

func record(m map[string]any) (cedargo.Record, error) {
	rm := cedargo.RecordMap{}
	for k, v := range m {
		cv, err := value(v)
		if err != nil {
			return cedargo.Record{}, fmt.Errorf("%s: %w", k, err)
		}
		if cv != nil {
			rm[cedargo.String(k)] = cv
		}
	}
	return cedargo.NewRecord(rm), nil
}

func value(v any) (cedargo.Value, error) {
	switch v := v.(type) {
	case nil:
		return nil, nil
	case cedargo.Value:
		return v, nil
	case string:
		return cedargo.String(v), nil
	case bool:
		return cedargo.Boolean(v), nil
	case time.Time:
		return cedargo.NewDatetime(v), nil
	case time.Duration:
		return cedargo.NewDuration(v), nil
	case float64:
		if v == math.Trunc(v) && math.Abs(v) < 1<<53 {
			return cedargo.Long(int64(v)), nil
		}
		return cedargo.NewDecimalFromFloat(v)
	case map[string]any:
		return record(v)
	case []string:
		set := make([]cedargo.Value, len(v))
		for i, s := range v {
			set[i] = cedargo.String(s)
		}
		return cedargo.NewSet(set...), nil
	case []any:
		set := make([]cedargo.Value, 0, len(v))
		for _, x := range v {
			cv, err := value(x)
			if err != nil {
				return nil, err
			}
			if cv != nil {
				set = append(set, cv)
			}
		}
		return cedargo.NewSet(set...), nil
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return cedargo.Long(rv.Int()), nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32:
		return cedargo.Long(int64(rv.Uint())), nil
	case reflect.String:
		return cedargo.String(rv.String()), nil
	}
	return nil, fmt.Errorf("a %s has no Cedar value", strings.TrimPrefix(fmt.Sprintf("%T", v), "*"))
}
