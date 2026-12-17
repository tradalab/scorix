package authz

import (
	"context"
	"slices"
	"sort"

	"github.com/tradalab/scorix/kernel"
)

// RoleSource is the declared roles subject holds from how it signed in, such as its identity
// provider's groups, read from the call in ctx; nil holds none.
type RoleSource func(ctx context.Context, subject string) []string

// SubjectSource is an Engine that knows its subjects' properties; New uses it when
// Options.Subject is nil.
type SubjectSource interface {
	SubjectOf(ctx context.Context, p kernel.Principal) (map[string]any, error)
}

// ClaimEngine allows a permission when a role its RoleSource names holds it among the declared
// roles. It keeps no store, so it grants nothing on a resource and writes no grant.
type ClaimEngine struct {
	holders map[string][]string
	src     RoleSource
}

var (
	_ Engine        = (*ClaimEngine)(nil)
	_ Enumerator    = (*ClaimEngine)(nil)
	_ SubjectSource = (*ClaimEngine)(nil)
)

// NewClaimEngine maps the roles src names to the permissions roles declares for them.
func NewClaimEngine(roles []Role, src RoleSource) *ClaimEngine {
	e := &ClaimEngine{holders: map[string][]string{}, src: src}
	for _, r := range roles {
		for _, p := range r.Permissions {
			e.holders[p] = append(e.holders[p], r.Name)
		}
	}
	return e
}

func (e *ClaimEngine) Check(ctx context.Context, r Request) (Decision, error) {
	for _, role := range e.src(ctx, r.Subject.ID) {
		if slices.Contains(e.holders[r.Action], role) {
			return Decision{Allow: true, Reason: "role " + role, Context: map[string]any{"role": role, "scope": "global", "source": "claim"}}, nil
		}
	}
	return Decision{Reason: "no role from the caller's groups grants " + r.Action}, nil
}

func (e *ClaimEngine) Permissions(ctx context.Context, subject Entity) ([]string, error) {
	held := e.src(ctx, subject.ID)
	var out []string
	for perm, roles := range e.holders {
		if slices.ContainsFunc(roles, func(r string) bool { return slices.Contains(held, r) }) {
			out = append(out, perm)
		}
	}
	sort.Strings(out)
	return out, nil
}

// SubjectOf gives the subject its roles, so the Authorizer's Superuser role counts.
func (e *ClaimEngine) SubjectOf(ctx context.Context, p kernel.Principal) (map[string]any, error) {
	return ClaimSubject(e.src)(ctx, p)
}

// ClaimSubject is a SubjectFunc giving each subject the property "roles" from src.
func ClaimSubject(src RoleSource) SubjectFunc {
	return func(ctx context.Context, p kernel.Principal) (map[string]any, error) {
		roles := src(ctx, p.ID)
		if len(roles) == 0 {
			return nil, nil
		}
		return map[string]any{"roles": roles}, nil
	}
}
