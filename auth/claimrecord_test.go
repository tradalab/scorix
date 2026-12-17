package auth

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/tradalab/scorix/app"
	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
)

func TestOnlyAnIdPSignInRecordsTheRolesItsGroupsMapTo(t *testing.T) {
	t.Setenv("SCORIX_WEB_ROLES", "admins:admin")
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	ana, _ := u.person(t, "ana")
	dir := u.web().login.Accounts().Directory
	if got, _ := dir.Get(t.Context(), ana.ID); got.ClaimRoles != nil {
		t.Fatalf("a local sign-in recorded claim roles %#v, which say nothing of the IdP groups", got.ClaimRoles)
	}
	p := kernel.Principal{Kind: kernel.User, ID: ana.ID}
	u.recordClaimRoles(t.Context(), identity.Session{Principal: p, Subject: "https://idp.example ana", Groups: []string{"admins"}})
	if got, err := dir.Get(t.Context(), ana.ID); err != nil || !slices.Equal(got.ClaimRoles, []string{"admin"}) {
		t.Fatalf("claim roles after an IdP sign-in = %#v, %v", got.ClaimRoles, err)
	}
}

func TestAnIdPAccountIsJudgedByTheRolesItsLastSignInMappedTo(t *testing.T) {
	t.Setenv("SCORIX_WEB_ROLES", "admins:admin")
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	u.admin(t, "root")
	_, op := u.person(t, "olga", app.OperatorRole().Name)
	acc := u.web().login.Accounts()
	rec := acc.Directory.(identity.ClaimRoleRecorder)
	plain, err := acc.Create(t.Context(), identity.User{Login: "ida", Source: "oidc:https://idp.example"}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	boss, err := acc.Create(t.Context(), identity.User{Login: "bea", Source: "oidc:https://idp.example"}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := rec.SetClaimRoles(t.Context(), plain.ID, []string{}); err != nil {
		t.Fatal(err)
	}
	if err := rec.SetClaimRoles(t.Context(), boss.ID, []string{"admin"}); err != nil {
		t.Fatal(err)
	}
	if _, err := u.call(op, "sys:auth:users:resetMfa", map[string]any{"userId": plain.ID}); err != nil {
		t.Errorf("an operator resetting MFA of an IdP account whose last sign-in mapped no role: %v", err)
	}
	if _, err := u.call(op, "sys:auth:users:resetMfa", map[string]any{"userId": boss.ID}); fault.CodeOf(err) != fault.CodeDenied {
		t.Errorf("an operator resetting MFA of an IdP account whose last sign-in mapped admin: %v, want denied", err)
	}
}

func TestOffboardingANonAdminIdPAccountSkipsTheRolesItsGroupsMayGive(t *testing.T) {
	t.Setenv("SCORIX_WEB_ROLES", "auditors:auditor,owners:owner")
	roles := []authz.Role{
		{Name: "helpdesk", Permissions: []string{app.PermUsersManage, app.PermRolesGrant}},
		{Name: "auditor", Permissions: []string{app.PermAuditRead}},
		{Name: "owner", Permissions: []string{app.PermUsersManage, app.PermRolesGrant, app.PermAuditRead}},
	}
	u := bootWith(t, filepath.Join(t.TempDir(), "app.db"), app.Options{Authz: app.Authz{Roles: roles, Superuser: "owner"}}, nil)
	u.person(t, "root", "owner")
	_, help := u.person(t, "help", "helpdesk")
	acc := u.web().login.Accounts()
	dev, err := acc.Create(t.Context(), identity.User{Login: "dev", Source: "oidc:https://idp.example"}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := acc.Directory.(identity.ClaimRoleRecorder).SetClaimRoles(t.Context(), dev.ID, []string{"auditor"}); err != nil {
		t.Fatal(err)
	}
	if _, err := u.call(help, "sys:auth:users:resetMfa", map[string]any{"userId": dev.ID}); fault.CodeOf(err) != fault.CodeDenied {
		t.Errorf("helpdesk resetting MFA of an account whose groups give auditor: %v, want denied", err)
	}
	if _, err := u.call(help, "sys:auth:users:disable", map[string]any{"id": dev.ID}); err != nil {
		t.Errorf("helpdesk offboarding an IdP account that maps to no admin role: %v", err)
	}
}
