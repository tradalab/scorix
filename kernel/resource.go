package kernel

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/tradalab/scorix/fault"
)

// ResourcePolicy is a Policy that can also decide on one resource; nil lets the call through.
type ResourcePolicy interface {
	AllowOn(ctx context.Context, p Principal, permission string, r Resource) error
}

// ResourcePlanner narrows a listing of typ to what p may see under permission.
type ResourcePlanner interface {
	PlanFor(ctx context.Context, p Principal, permission, typ string) (Filter, error)
}

// ResourceRef is the resource a Rule checks: of Type, its id read from the request field Field.
type ResourceRef struct {
	Type  string
	Field string
}

type FilterKind string

const (
	FilterAlways FilterKind = "always"
	FilterNever  FilterKind = "never"
	FilterIDs    FilterKind = "ids"
	FilterCond   FilterKind = "cond"
	FilterCheck  FilterKind = "check"
)

// Filter is which resources of a listing the caller may see: all, none, those in IDs, those
// matching Cond, or (FilterCheck) each one to be checked after it is read.
type Filter struct {
	Kind FilterKind
	IDs  []string
	Cond *Cond
}

type CondOp string

const (
	CondEq  CondOp = "eq"
	CondNe  CondOp = "ne"
	CondIn  CondOp = "in"
	CondAnd CondOp = "and"
	CondOr  CondOp = "or"
	CondNot CondOp = "not"
)

// Cond is a condition on resource attributes: Attr compared with Value (eq, ne) or Values
// (in), or Args combined (and, or, not with one arg).
type Cond struct {
	Op     CondOp
	Attr   string
	Value  any
	Values []any
	Args   []Cond
}

type filterKey struct{}

func WithFilter(ctx context.Context, f Filter) context.Context {
	return context.WithValue(ctx, filterKey{}, f)
}

// FilterFrom is false when the call was admitted without a planned filter.
func FilterFrom(ctx context.Context) (Filter, bool) {
	f, ok := ctx.Value(filterKey{}).(Filter)
	return f, ok
}

// AdmitRequest enforces Agent, Acr and MaxAge (fault.CodeStepUp), holds Permission to the
// WithAbilities limit, checks it on Resource through a ResourcePolicy (fault.CodeInvalid without
// the field, CodeNotFound for a HideDenied refusal) and puts a planned Filter, or none, in ctx.
func (r Rule) AdmitRequest(ctx context.Context, p Principal, pol Policy) (context.Context, error) {
	ctx = context.WithValue(WithPolicy(ctx, pol), filterKey{}, nil)
	if err := r.admitCaller(ctx, p); err != nil {
		return ctx, err
	}
	if err := r.admitAge(ctx); err != nil {
		return ctx, err
	}
	if r.Permission == "" {
		return ctx, nil
	}
	if err := beyondAbilities(ctx, r.Permission); err != nil {
		return ctx, err
	}
	rp, onResource := pol.(ResourcePolicy)
	planner, planned := pol.(ResourcePlanner)
	listOnly := r.Resource.Type == "" && r.ResourceList != "" && planned
	switch {
	case r.Resource.Type != "" && onResource:
		res, err := r.resource(ctx)
		if err != nil {
			return ctx, err
		}
		if err := r.hide(r.refusal(rp.AllowOn(ctx, p, r.Permission, res))); err != nil {
			return ctx, err
		}
	case !listOnly:
		if err := r.hide(r.refusal(pol.Allow(ctx, p, r.Permission))); err != nil {
			return ctx, err
		}
	}
	if r.ResourceList != "" && planned {
		f, err := planner.PlanFor(ctx, p, r.Permission, r.ResourceList)
		if err != nil {
			return ctx, r.refusal(err)
		}
		ctx = WithFilter(ctx, f)
	}
	return ctx, nil
}

func (r Rule) admitAge(ctx context.Context) error {
	if r.MaxAge <= 0 {
		return nil
	}
	info, _ := AuthInfoFrom(ctx)
	if AtDevice(ctx) || (!info.AuthTime.IsZero() && time.Since(info.AuthTime) <= r.MaxAge) {
		return nil
	}
	err := fault.Errorf(fault.CodeStepUp, "this call needs a sign-in within the last %s", r.MaxAge).With("max_age", int64(r.MaxAge/time.Second))
	if r.Acr != "" {
		err = err.With("acr", r.Acr)
	}
	return err
}

func (r Rule) resource(ctx context.Context) (Resource, error) {
	invalid := fault.Errorf(fault.CodeInvalid, "this call needs field %s to name the %s it acts on", r.Resource.Field, r.Resource.Type).With("field", r.Resource.Field)
	fields, ok := RequestFrom(ctx)
	if !ok {
		return Resource{}, invalid
	}
	id, ok := fields.Field(r.Resource.Field)
	if !ok || id == "" {
		return Resource{}, invalid
	}
	return Resource{Type: r.Resource.Type, ID: id}, nil
}

func (r Rule) hide(err error) error {
	if err == nil || !r.HideDenied || r.Resource.Type == "" || fault.CodeOf(err) != fault.CodeDenied {
		return err
	}
	return fault.New(fault.CodeNotFound, fmt.Sprintf("no such %s", r.Resource.Type))
}

type policyKey struct{}

// WithPolicy names the Policy that admitted the call; AdmitRequest calls it.
func WithPolicy(ctx context.Context, pol Policy) context.Context {
	return context.WithValue(ctx, policyKey{}, pol)
}

// PolicyFrom is false when no Rule admitted the call.
func PolicyFrom(ctx context.Context) (Policy, bool) {
	pol, ok := ctx.Value(policyKey{}).(Policy)
	return pol, ok && pol != nil
}

type abilitiesKey struct{}

// WithAbilities limits the call to the permissions its credential carries, such as an access
// token's scopes; "*" carries all. AdmitRequest, PostFilter and Decide refuse any other
// permission before asking a policy.
func WithAbilities(ctx context.Context, abilities []string) context.Context {
	return context.WithValue(ctx, abilitiesKey{}, slices.Clone(abilities))
}

// AbilitiesFrom is false when the credential carries no limit of its own. The slice is a copy.
func AbilitiesFrom(ctx context.Context) ([]string, bool) {
	a, ok := ctx.Value(abilitiesKey{}).([]string)
	return slices.Clone(a), ok
}

// WithinAbilities reports whether the credential's abilities, if it carries any, include
// permission; ask it with "*" to learn whether they carry every permission.
func WithinAbilities(ctx context.Context, permission string) bool {
	return beyondAbilities(ctx, permission) == nil
}

func beyondAbilities(ctx context.Context, permission string) error {
	a, ok := ctx.Value(abilitiesKey{}).([]string)
	if !ok || slices.Contains(a, permission) || slices.Contains(a, "*") {
		return nil
	}
	return fault.Errorf(fault.CodeDenied, "the access token's abilities do not include %s", permission).With("permission", permission)
}

// Decide is whether p holds permission on r under pol, as a gate decides it: AllowOn when pol
// is a ResourcePolicy and r names a type, else Allow, after any WithAbilities limit. A refusal
// is fault.CodeDenied.
func Decide(ctx context.Context, p Principal, pol Policy, permission string, r Resource) error {
	if err := beyondAbilities(ctx, permission); err != nil {
		return err
	}
	rule := Rule{Permission: permission}
	if rp, ok := pol.(ResourcePolicy); ok && r.Type != "" {
		return rule.refusal(rp.AllowOn(ctx, p, permission, r))
	}
	return rule.refusal(pol.Allow(ctx, p, permission))
}

// Can asks, inside a handler, whether the caller holds permission on r under the policy that
// admitted the call. A call no Authenticator named a caller for is let through, as its gate did;
// a named caller with no admitting policy is fault.CodeDenied.
func Can(ctx context.Context, permission string, r Resource) error {
	p, named := PrincipalFrom(ctx)
	pol, admitted := PolicyFrom(ctx)
	switch {
	case !named:
		return nil
	case !admitted:
		return fault.Errorf(fault.CodeDenied, "this call needs %s and no policy admitted it", permission).With("permission", permission)
	}
	return Decide(ctx, p, pol, permission, r)
}

// RequireRecentSignIn is fault.CodeStepUp, with detail max_age in seconds, unless the caller
// signed in within maxAge or is at the device; a call with no named caller passes.
func RequireRecentSignIn(ctx context.Context, maxAge time.Duration) error {
	if _, named := PrincipalFrom(ctx); !named {
		return nil
	}
	return Rule{MaxAge: maxAge}.admitAge(ctx)
}
