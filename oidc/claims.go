package oidc

import (
	"context"
	"slices"
	"strings"

	"github.com/tradalab/scorix/kernel"
)

// ClaimStrings reads the claim at path, a top-level name or a dotted path such as
// "realm_access.roles": a string, a list's strings, or an object's keys sorted. Anything else is nil.
func ClaimStrings(claims map[string]any, path string) []string {
	v, ok := claims[path]
	if !ok {
		v = claimAt(claims, strings.Split(path, "."))
	}
	switch vs := v.(type) {
	case string:
		return []string{vs}
	case []string:
		return slices.Clone(vs)
	case []any:
		var out []string
		for _, x := range vs {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}
		return out
	case map[string]any:
		out := make([]string, 0, len(vs))
		for k := range vs {
			out = append(out, k)
		}
		slices.Sort(out)
		return out
	}
	return nil
}

func claimAt(claims map[string]any, steps []string) any {
	var v any = claims
	for _, step := range steps {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[step]
	}
	return v
}

// RolesFromClaim reads role names, for authz.NewClaimEngine, from the claim at path of the token
// the caller in ctx signed in with, and only for that caller. mapping turns a claim value into
// the declared roles it gives; nil takes values as role names.
func RolesFromClaim(path string, mapping map[string][]string) func(ctx context.Context, subject string) []string {
	return func(ctx context.Context, subject string) []string {
		if p, ok := kernel.PrincipalFrom(ctx); !ok || p.ID != subject {
			return nil
		}
		id, ok := IdentityFrom(ctx)
		if !ok {
			return nil
		}
		values := ClaimStrings(id.Claims, path)
		if mapping == nil {
			return values
		}
		var out []string
		for _, v := range values {
			for _, r := range mapping[v] {
				if !slices.Contains(out, r) {
					out = append(out, r)
				}
			}
		}
		return out
	}
}
