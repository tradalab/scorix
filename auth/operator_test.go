package auth

import (
	"path/filepath"
	"testing"

	"github.com/tradalab/scorix/app"
	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
)

func TestAnOperatorRunsAccountsButGivesNoRoleAndTouchesNoAdmin(t *testing.T) {
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	operator := app.OperatorRole().Name
	u.admin(t, "root")
	boss, _ := u.person(t, "boss", app.DefaultAdminRole().Name)
	_, op := u.person(t, "olga", operator)
	made, err := u.call(op, "sys:auth:users:create", map[string]any{"login": "ben", "password": strongPassword})
	if err != nil {
		t.Fatalf("an operator creating a plain user: %v", err)
	}
	ben := made["id"].(string)
	if _, err := u.call(op, "sys:auth:users:disable", map[string]any{"id": ben}); err != nil {
		t.Fatalf("an operator disabling a plain user: %v", err)
	}
	if _, err := u.call(op, "sys:auth:users:revokeSessions", map[string]any{"userId": ben}); err != nil {
		t.Fatalf("an operator ending a user's sessions: %v", err)
	}
	if _, err := u.call(op, "sys:auth:audit:list", map[string]any{}); err != nil {
		t.Fatalf("an operator reading the audit log: %v", err)
	}
	denied := map[string]struct {
		name string
		req  map[string]any
	}{
		"create an admin":          {"sys:auth:users:create", map[string]any{"login": "eve", "password": strongPassword, "roles": []string{"admin"}}},
		"make a user admin":        {"sys:auth:users:update", map[string]any{"id": ben, "roles": map[string]any{"roles": []string{"admin"}}}},
		"invite an admin":          {"sys:auth:users:invite", map[string]any{"login": "eve", "roles": []string{"admin"}}},
		"reset an admin password":  {"sys:auth:users:resetPassword", map[string]any{"id": boss.ID}},
		"disable an admin":         {"sys:auth:users:disable", map[string]any{"id": boss.ID}},
		"delete an admin":          {"sys:auth:users:delete", map[string]any{"id": boss.ID}},
		"reset an admin's MFA":     {"sys:auth:users:resetMfa", map[string]any{"userId": boss.ID}},
		"link an IdP to an admin":  {"sys:auth:users:link", map[string]any{"id": boss.ID, "source": "oidc:https://idp.example", "subject": "x"}},
		"bind a role directly":     {"sys:auth:bindings:grant", map[string]any{"subjectKind": "user", "subjectId": ben, "role": operator}},
		"revoke an admin's tokens": {"sys:auth:users:tokens:revoke", map[string]any{"userId": boss.ID, "all": true}},
	}
	for what, c := range denied {
		if _, err := u.call(op, c.name, c.req); fault.CodeOf(err) != fault.CodeDenied {
			t.Errorf("an operator may not %s: %s = %v, want denied", what, c.name, err)
		}
	}
	if after, err := u.web().login.Accounts().Directory.Get(t.Context(), boss.ID); err != nil || after.Disabled {
		t.Fatalf("the admin after the operator's tries: %+v, %v", after, err)
	}
}

func TestAnAccountThatMayHoldIdPClaimRolesIsManagedOnlyByWhoMayGrantThem(t *testing.T) {
	t.Setenv("SCORIX_WEB_ROLES", "admins:admin")
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	root := u.admin(t, "root")
	_, op := u.person(t, "olga", app.OperatorRole().Name)
	acc := u.web().login.Accounts()
	ida, err := acc.Create(t.Context(), identity.User{Login: "ida", Source: "oidc:https://idp.example"}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	cy, _ := u.person(t, "cy")
	if err := acc.Directory.Link(t.Context(), cy.ID, "oidc:https://idp.example", "cy"); err != nil {
		t.Fatal(err)
	}
	ben, _ := u.person(t, "ben")
	for who, id := range map[string]string{"an IdP account": ida.ID, "a local account linked to an IdP": cy.ID} {
		if _, err := u.call(op, "sys:auth:users:disable", map[string]any{"id": id}); fault.CodeOf(err) != fault.CodeDenied {
			t.Errorf("an operator disabling %s whose groups may make it an admin: %v, want denied", who, err)
		}
	}
	if _, err := u.call(op, "sys:auth:users:link", map[string]any{"id": ben.ID, "source": "oidc:https://idp.example", "subject": "ben"}); fault.CodeOf(err) != fault.CodeDenied {
		t.Errorf("an operator linking a plain account to an IdP: %v, want denied", err)
	}
	if _, err := u.call(op, "sys:auth:users:disable", map[string]any{"id": ben.ID}); err != nil {
		t.Errorf("an operator disabling a plain local account: %v", err)
	}
	if _, err := u.call(root, "sys:auth:users:disable", map[string]any{"id": ida.ID}); err != nil {
		t.Errorf("the superuser disabling an IdP account: %v", err)
	}
}

func TestTheLocalPrincipalIDIsSuperuserOnlyAtTheDevice(t *testing.T) {
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	if held, err := u.Superuser(caller(t.Context(), kernel.ViaIPC, app.LocalPrincipal())); !held || err != nil {
		t.Fatalf("the person at the device is not the superuser: %v", err)
	}
	if held, _ := u.Superuser(caller(t.Context(), kernel.ViaWebSocket, app.LocalPrincipal())); held {
		t.Fatal("a remote caller carrying the local principal's ID passed as the superuser")
	}
}

func TestAnOperatorNeitherUnblocksAnIdPSubjectNorRevokesAnInviteThatGivesRolesTheyCannotGrant(t *testing.T) {
	t.Setenv("SCORIX_WEB_ROLES", "admins:admin")
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	root := u.admin(t, "root")
	_, op := u.person(t, "olga", app.OperatorRole().Name)
	acc := u.web().login.Accounts()
	ida, err := acc.Create(t.Context(), identity.User{Login: "ida", Source: "oidc:https://idp.example"}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := acc.Directory.Link(t.Context(), ida.ID, "oidc:https://idp.example", "ida"); err != nil {
		t.Fatal(err)
	}
	if _, err := u.call(root, "sys:auth:users:delete", map[string]any{"id": ida.ID}); err != nil {
		t.Fatal(err)
	}
	unblock := map[string]any{"source": "oidc:https://idp.example", "subject": "ida"}
	if _, err := u.call(op, "sys:auth:users:unblock", unblock); fault.CodeOf(err) != fault.CodeDenied {
		t.Errorf("an operator unblocking a subject whose groups may make it an admin: %v, want denied", err)
	}
	if _, err := u.call(root, "sys:auth:users:invite", map[string]any{"login": "eve", "roles": []string{"admin"}}); err != nil {
		t.Fatal(err)
	}
	list, err := u.call(root, "sys:auth:invites:list", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	id := list["invites"].([]any)[0].(map[string]any)["id"]
	if _, err := u.call(op, "sys:auth:invites:revoke", map[string]any{"id": id}); fault.CodeOf(err) != fault.CodeDenied {
		t.Errorf("an operator revoking an admin invite: %v, want denied", err)
	}
	if _, err := u.call(root, "sys:auth:users:unblock", unblock); err != nil {
		t.Errorf("the superuser unblocking: %v", err)
	}
}
