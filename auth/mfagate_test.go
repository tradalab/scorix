package auth

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/tradalab/scorix/app"
	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/internal/ipc"
	"github.com/tradalab/scorix/kernel"
)

func gateCall(p kernel.Principal, token bool) context.Context {
	ctx := kernel.WithAuthInfo(kernel.WithPrincipal(context.Background(), p), kernel.AuthInfo{Amr: []string{"pwd"}})
	if token {
		ctx = kernel.WithAbilities(ctx, []string{"*"})
	}
	return ctx
}

func TestAServiceAccountIsNeverAskedForASecondFactorThroughAnMFARequiredRole(t *testing.T) {
	gate := mfaAtGate([]string{"admin"}, "mfa")
	admin := authz.Decision{Context: map[string]any{"role": "admin"}}
	if err := gate(gateCall(kernel.Principal{Kind: kernel.Service, ID: "bot"}, true), admin); err != nil {
		t.Fatalf("a service account was asked to step up: %v", err)
	}
	if err := gate(gateCall(kernel.Principal{Kind: kernel.User, ID: "ana"}, false), admin); fault.CodeOf(err) != fault.CodeStepUp {
		t.Fatalf("a person without MFA passed an MFA-required role: %v", err)
	}
}

func TestAnInteractiveOnlyRoleNeedsMFAForSessionsButNotForAPersonsToken(t *testing.T) {
	admin := authz.Decision{Context: map[string]any{"role": "admin"}}
	ana := kernel.Principal{Kind: kernel.User, ID: "ana"}
	interactive := mfaAtGate([]string{"admin:interactive"}, "mfa")
	if err := interactive(gateCall(ana, true), admin); err != nil {
		t.Fatalf("a personal token was asked to step up under admin:interactive: %v", err)
	}
	if err := interactive(gateCall(ana, false), admin); fault.CodeOf(err) != fault.CodeStepUp {
		t.Fatalf("a session without MFA passed admin:interactive: %v", err)
	}
	if err := mfaAtGate([]string{"admin"}, "mfa")(gateCall(ana, true), admin); fault.CodeOf(err) != fault.CodeStepUp {
		t.Fatalf("a personal token without MFA passed a plain MFA-required role: %v", err)
	}
}

func TestAnMFARequiredSuperuserWithoutMFAStillUsesWhatTheirOtherRolesAllow(t *testing.T) {
	t.Setenv("SCORIX_WEB_MFA_REQUIRED", "admin")
	roles := []authz.Role{
		{Name: "viewer", Permissions: []string{"doc.read"}},
		{Name: "helper", Permissions: []string{"doc.read", app.PermUsersManage}},
		{Name: "owner", Permissions: []string{"doc.read", "doc.write", "doc.share"}},
		{Name: "admin", Permissions: []string{app.PermUsersManage, app.PermRolesGrant, "doc.read", "doc.write", "doc.share"}},
	}
	u := bootWith(t, filepath.Join(t.TempDir(), "app.db"), app.Options{Authz: app.Authz{Roles: roles, Superuser: "admin"}}, func(a *appAuth) {
		for _, perm := range []string{"doc.read", "doc.share"} {
			name := "app:" + perm
			a.Command(name, func(context.Context, json.RawMessage, ipc.Stream) (any, error) { return nil, nil })
			a.Rule(name, kernel.Rule{Permission: perm, Effect: kernel.EffectMutating, Resource: kernel.ResourceRef{Type: "doc", Field: "id"}})
		}
	})
	acc := u.web().login.Accounts()
	ctx := context.Background()
	both, err := acc.Create(ctx, identity.User{Login: "ow"}, strongPassword, []string{"admin", "owner"})
	if err != nil {
		t.Fatal(err)
	}
	pwd := kernel.WithAuthInfo(u.token(t, both.ID, "*"), kernel.AuthInfo{Amr: []string{"pwd"}, AuthTime: time.Now()})
	if _, err := u.call(pwd, "app:doc.share", map[string]any{"id": "9"}); err != nil {
		t.Fatalf("a call owner allows, made by an admin and owner without MFA: %v", err)
	}
	_, err = u.call(pwd, "sys:auth:users:list", map[string]any{})
	if fault.CodeOf(err) != fault.CodeStepUp {
		t.Fatalf("a call only admin allows, made without MFA: %v, want a step-up", err)
	}
	mixed, err := acc.Create(ctx, identity.User{Login: "mixed"}, strongPassword, []string{"admin", "helper"})
	if err != nil {
		t.Fatal(err)
	}
	if err := u.web().grants.Grant(ctx, authz.Tuple{Subject: authz.Entity{Type: "user", ID: mixed.ID}, Relation: "owner", Resource: authz.Entity{Type: "doc", ID: "1"}}); err != nil {
		t.Fatal(err)
	}
	asMixed := kernel.WithAuthInfo(u.token(t, mixed.ID, "*"), kernel.AuthInfo{Amr: []string{"pwd"}, AuthTime: time.Now()})
	if _, err := u.call(asMixed, "app:doc.share", map[string]any{"id": "1"}); err != nil {
		t.Fatalf("a call owner on doc 1 allows: %v", err)
	}
	if _, err := u.call(asMixed, "app:doc.share", map[string]any{"id": "2"}); fault.CodeOf(err) != fault.CodeStepUp {
		t.Fatalf("a call on doc 2, which only admin allows: %v, want a step-up", err)
	}
	for role, want := range map[string]string{"viewer": "", "owner": fault.CodeStepUp, "admin": fault.CodeStepUp} {
		_, err := u.call(asMixed, "sys:auth:users:create", map[string]any{"login": "new-" + role, "password": strongPassword, "roles": []string{role}})
		if fault.CodeOf(err) != want {
			t.Errorf("giving %s through helper, without MFA: %v, want code %q", role, err, want)
		}
	}
	for perm, want := range map[string]string{"doc.read": "", "doc.share": fault.CodeStepUp} {
		f, err := u.Authz().PlanFor(asMixed, kernel.Principal{Kind: kernel.User, ID: mixed.ID}, perm, "doc")
		if fault.CodeOf(err) != want || (want == "" && f.Kind != kernel.FilterAlways) {
			t.Errorf("a list needing %s: %+v %v, want code %q", perm, f, err, want)
		}
	}
}
