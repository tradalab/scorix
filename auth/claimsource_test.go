package auth

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/kernel"
)

func twoIdPs(roles map[string][]string) WebAuth {
	return WebAuth{Local: true, Providers: []OIDCProvider{
		{Name: "corp", Issuer: "https://corp.example", ClientID: "app"},
		{Name: "partner", Issuer: "https://partner.example/", ClientID: "app"},
	}, ClaimRoles: roles}
}

func signedInAt(issuer string, groups ...string) context.Context {
	sess := identity.Session{Subject: issuer + " ana"}
	ctx := identity.WithGroupsFrom(context.Background(), sess.Issuer(), groups)
	return kernel.WithPrincipal(ctx, kernel.Principal{Kind: kernel.User, ID: "ana"})
}

func TestAGroupFromASecondIdPGrantsNoRole(t *testing.T) {
	c := twoIdPs(map[string][]string{"corp|admins": {"admin"}, "https://partner.example|ops": {"ops"}, "*": {"viewer"}})
	if err := c.validate(); err != nil {
		t.Fatal(err)
	}
	roles := c.roleSource()
	if got := roles(signedInAt("https://partner.example", "admins"), "ana"); !slices.Equal(got, []string{"viewer"}) {
		t.Errorf("admins from the partner IdP hold %v, want only the star role", got)
	}
	if got := roles(signedInAt("https://corp.example", "admins"), "ana"); !slices.Equal(got, []string{"admin", "viewer"}) {
		t.Errorf("admins from the corp IdP hold %v", got)
	}
	if got := roles(signedInAt("https://partner.example/", "ops"), "ana"); !slices.Equal(got, []string{"ops", "viewer"}) {
		t.Errorf("ops named by the partner's issuer hold %v", got)
	}
	if got := roles(signedInAt("", "admins"), "ana"); slices.Contains(got, "admin") {
		t.Errorf("admins of the app's own accounts hold %v", got)
	}
}

func TestAnUnqualifiedGroupWithTwoIdPsDoesNotStart(t *testing.T) {
	err := twoIdPs(map[string][]string{"admins": {"admin"}}).validate()
	if err == nil || !strings.Contains(err.Error(), "corp|admins") {
		t.Fatalf("an unqualified group with two IdPs: %v", err)
	}
	if err := twoIdPs(map[string][]string{"elsewhere|admins": {"admin"}}).validate(); err == nil {
		t.Fatal("a mapping naming no provider was taken")
	}
	one := WebAuth{Providers: []OIDCProvider{{Name: "corp", Issuer: "https://corp.example", ClientID: "app"}}, ClaimRoles: map[string][]string{"admins": {"admin"}}}
	if err := one.validate(); err != nil {
		t.Fatalf("an unqualified group with one IdP: %v", err)
	}
	if got := one.roleSource()(signedInAt("https://corp.example", "admins"), "ana"); !slices.Equal(got, []string{"admin"}) {
		t.Errorf("with one IdP an unqualified group holds %v", got)
	}
}

func TestAProviderMayNotTakeANameRolesKeepForOtherSources(t *testing.T) {
	c := WebAuth{Providers: []OIDCProvider{{Name: "proxy", Issuer: "https://p.example", ClientID: "app"}}, ClaimRoles: map[string][]string{"admins": {"admin"}}}
	if err := c.validate(); err == nil || !strings.Contains(err.Error(), "rename it") {
		t.Fatalf("a provider named proxy: %v", err)
	}
}
