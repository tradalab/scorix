package oidc

import (
	"context"
	"slices"
	"testing"

	"github.com/golang-jwt/jwt/v5"

	"github.com/tradalab/scorix/kernel"
)

func TestRolesFromAClaimAreTheCallersOwnMappedToDeclaredRoles(t *testing.T) {
	p := newIDP(t)
	a := authenticator(t, p, Config{})
	tok := p.sign(t, "rsa1", p.claims(jwt.MapClaims{"realm_access": map[string]any{"roles": []any{"doc-editors", "ops", "other"}}}))
	ctx, err := a.Authenticate(context.Background(), kernel.Call{Header: bearer(tok)})
	if err != nil {
		t.Fatal(err)
	}
	mapped := RolesFromClaim("realm_access.roles", map[string][]string{"doc-editors": {"editor"}, "ops": {"admin", "editor"}})
	if got := mapped(ctx, "u-1"); !slices.Equal(got, []string{"editor", "admin"}) {
		t.Fatalf("mapped roles = %v", got)
	}
	if got := RolesFromClaim("realm_access.roles", nil)(ctx, "u-1"); len(got) != 3 {
		t.Fatalf("unmapped roles = %v", got)
	}
	if got := mapped(ctx, "u-2"); got != nil {
		t.Fatalf("another subject took the caller's claim: %v", got)
	}
	if got := mapped(context.Background(), "u-1"); got != nil {
		t.Fatalf("roles with no token: %v", got)
	}
}
