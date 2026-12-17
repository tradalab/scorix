package auth

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/tradalab/scorix/app"
	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/internal/ipc"
	"github.com/tradalab/scorix/kernel"
)

func peerApp(t *testing.T, opts app.Options, permission string) *appAuth {
	t.Helper()
	opts.URL = "scorix://app/index.html"
	a, err := newApp(opts)
	if err != nil {
		t.Fatal(err)
	}
	a.Serve("scorix", fstest.MapFS{"index.html": {Data: []byte("<html></html>")}})
	a.Command("doc:edit", func(context.Context, json.RawMessage, ipc.Stream) (any, error) { return "edited", nil })
	a.Rule("doc:edit", kernel.Rule{Permission: permission, Effect: kernel.EffectMutating})
	a.Handler()
	return a
}

func signedInByPeers(t *testing.T) {
	t.Helper()
	t.Setenv("SCORIX_WEB_LOCAL", "")
	t.Setenv("SCORIX_WEB_ROLES", "")
	t.Setenv("SCORIX_AUTHZ_MODE", "")
	t.Setenv("SCORIX_WEB_PEERS", "203.0.113.6=ana,203.0.113.7=bo")
}

func TestWebModeWithSignInButNoPolicyRefusesToStart(t *testing.T) {
	signedInByPeers(t)
	err := peerApp(t, app.Options{}, "doc.edit").authFailure()
	if !isNoPolicy(err) {
		t.Fatalf("web mode with many people and no policy started: %v", err)
	}
	for _, fix := range []string{"SCORIX_WEB_LOCAL=1", "app.Options.Authz.Engine", "SCORIX_WEB_ROLES", "app.Options.Policy", "SCORIX_AUTHZ_MODE=allow-all"} {
		if !strings.Contains(err.Error(), fix) {
			t.Errorf("the refusal does not name the fix %s: %v", fix, err)
		}
	}
	if err := peerApp(t, app.Options{}, "").authFailure(); err != nil {
		t.Fatalf("an app that declares no permission was refused: %v", err)
	}
	t.Setenv("SCORIX_WEB_ROLES", "ana:editor")
	roles := peerApp(t, app.Options{Authz: app.Authz{Roles: []authz.Role{{Name: "editor", Permissions: []string{"doc.edit"}}}}}, "doc.edit")
	if err := roles.authFailure(); err != nil {
		t.Fatalf("SCORIX_WEB_ROLES did not count as a policy: %v", err)
	}
	if _, err := roles.invoke(remote("bo"), "doc:edit", nil); fault.CodeOf(err) != fault.CodeDenied {
		t.Fatalf("a peer outside SCORIX_WEB_ROLES was let through: %v", err)
	}
	t.Setenv("SCORIX_WEB_ROLES", "")
	everyone := kernel.PolicyFunc(func(context.Context, kernel.Principal, string) error { return nil })
	if err := peerApp(t, app.Options{Policy: everyone}, "doc.edit").authFailure(); err != nil {
		t.Fatalf("Options.Policy did not count as a policy: %v", err)
	}

	t.Setenv("SCORIX_WEB_PEERS", "")
	desk, err := newApp(app.Options{URL: "scorix://app/index.html"})
	if err != nil {
		t.Fatal(err)
	}
	desk.Command("doc:edit", func(context.Context, json.RawMessage, ipc.Stream) (any, error) { return "edited", nil })
	desk.Rule("doc:edit", kernel.Rule{Permission: "doc.edit", Effect: kernel.EffectMutating})
	if err := desk.startAuthz(false); err != nil {
		t.Fatalf("a desktop app needs config to start: %v", err)
	}
	if _, err := desk.invoke(caller(context.Background(), kernel.ViaIPC, app.LocalPrincipal()), "doc:edit", nil); err != nil {
		t.Fatalf("the person at the device was refused: %v", err)
	}
}

func TestAllowAllMustBeChosenExplicitly(t *testing.T) {
	signedInByPeers(t)
	t.Setenv("SCORIX_AUTHZ_MODE", "disabled")
	if err := peerApp(t, app.Options{}, "doc.edit").authFailure(); !isNoPolicy(err) {
		t.Fatalf("SCORIX_AUTHZ_MODE=disabled stood in for allow-all: %v", err)
	}
	t.Setenv("SCORIX_AUTHZ_MODE", "allow-everyone")
	if err := peerApp(t, app.Options{}, "doc.edit").authFailure(); err == nil || !strings.Contains(err.Error(), "allow-all") {
		t.Fatalf("an unknown mode: %v", err)
	}
	t.Setenv("SCORIX_AUTHZ_MODE", "allow-all")
	byEnv := peerApp(t, app.Options{}, "doc.edit")
	if err := byEnv.authFailure(); err != nil {
		t.Fatalf("SCORIX_AUTHZ_MODE=allow-all: %v", err)
	}
	if _, err := byEnv.invoke(remote("bo"), "doc:edit", nil); err != nil {
		t.Fatalf("allow-all refused a signed-in peer: %v", err)
	}
	t.Setenv("SCORIX_AUTHZ_MODE", "")
	byOption := peerApp(t, app.Options{Authz: app.Authz{AllowAll: true}}, "doc.edit")
	if err := byOption.authFailure(); err != nil {
		t.Fatalf("Authz.AllowAll: %v", err)
	}
	if _, err := byOption.invoke(remote("bo"), "doc:edit", nil); err != nil {
		t.Fatalf("Authz.AllowAll refused a signed-in peer: %v", err)
	}
}

func resourceDocApp(t *testing.T, opts app.Options) userApp {
	t.Helper()
	opts.Authz.Roles, opts.Authz.Superuser = docRoles, "admin"
	return bootWith(t, filepath.Join(t.TempDir(), "app.db"), opts, func(a *appAuth) {
		for _, perm := range []string{"doc.read", "doc.write", "doc.share"} {
			name := "app:" + perm
			a.Command(name, func(context.Context, json.RawMessage, ipc.Stream) (any, error) { return nil, nil })
			a.Rule(name, kernel.Rule{Permission: perm, Effect: kernel.EffectMutating, Resource: kernel.ResourceRef{Type: "doc", Field: "id"}})
		}
	})
}

func (u userApp) token(t *testing.T, userID string, abilities ...string) context.Context {
	t.Helper()
	text, _, err := u.web().pats.Issue(context.Background(), defaultTokenPrefix, userID, "ci", abilities, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, err := u.bearer(t, text)
	if err != nil {
		t.Fatal(err)
	}
	return ctx
}

func TestATokenCanUseAWriteGrantItsOwnerHoldsOnOneResource(t *testing.T) {
	u := resourceDocApp(t, app.Options{})
	root := u.admin(t, "root")
	ana, _ := u.person(t, "ana")
	if _, err := u.call(root, "sys:auth:grants:grant", map[string]any{"subjectKind": "user", "subjectId": ana.ID, "role": "editor", "resourceType": "doc", "resourceId": "1"}); err != nil {
		t.Fatal(err)
	}
	tok := u.token(t, ana.ID, "doc.write")
	if _, err := u.call(tok, "app:doc.write", map[string]any{"id": "1"}); err != nil {
		t.Fatalf("a token was cut down to its owner's global roles: %v", err)
	}
	if _, err := u.call(tok, "app:doc.write", map[string]any{"id": "2"}); fault.CodeOf(err) != fault.CodeDenied {
		t.Fatalf("a token wrote a resource its owner holds no grant on: %v", err)
	}
	if _, err := u.call(tok, "app:doc.read", map[string]any{"id": "1"}); fault.CodeOf(err) != fault.CodeDenied {
		t.Fatalf("a token used a permission outside its abilities: %v", err)
	}
}

type ownerEngine struct {
	mu    sync.Mutex
	owner string
	asked []string
}

func (e *ownerEngine) Check(_ context.Context, r authz.Request) (authz.Decision, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.asked = append(e.asked, r.Subject.ID+" "+r.Action+" "+r.Resource.Type+":"+r.Resource.ID)
	return authz.Decision{Allow: r.Subject.ID == e.owner && r.Action == "doc.write" && r.Resource.ID == "1"}, nil
}

func TestUnderAnExternalEngineATokenIsDecidedByThatEngine(t *testing.T) {
	engine := &ownerEngine{}
	u := resourceDocApp(t, app.Options{Authz: app.Authz{Engine: engine}})
	ana, _ := u.person(t, "ana")
	engine.mu.Lock()
	engine.owner = ana.ID
	engine.mu.Unlock()
	tok := u.token(t, ana.ID, "*")
	if _, err := u.call(tok, "app:doc.write", map[string]any{"id": "1"}); err != nil {
		t.Fatalf("the engine allowed the owner but the token was refused: %v", err)
	}
	if _, err := u.call(tok, "app:doc.write", map[string]any{"id": "2"}); fault.CodeOf(err) != fault.CodeDenied {
		t.Fatalf("the engine refused the owner but the token went through: %v", err)
	}
	engine.mu.Lock()
	defer engine.mu.Unlock()
	if !slices.Contains(engine.asked, ana.ID+" doc.write doc:1") {
		t.Fatalf("the engine was not asked as the token's owner: %v", engine.asked)
	}
}

func liveSessions(t *testing.T, u userApp, id string) int {
	t.Helper()
	list, err := u.web().sessions.Store.BySubject(context.Background(), kernel.Principal{Kind: kernel.User, ID: id})
	if err != nil {
		t.Fatal(err)
	}
	return len(list)
}

func TestRevokingAccessEndsTheUsersSessions(t *testing.T) {
	u := resourceDocApp(t, app.Options{})
	root := u.admin(t, "root")
	must := func(name string, req map[string]any) map[string]any {
		t.Helper()
		out, err := u.call(root, name, req)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return out
	}
	ana, _ := u.person(t, "ana", "editor")
	must("sys:auth:bindings:revoke", map[string]any{"subjectKind": "user", "subjectId": ana.ID, "role": "editor"})
	if n := liveSessions(t, u, ana.ID); n != 0 {
		t.Fatalf("revoking a role binding left %d of ana's sessions alive", n)
	}
	team := must("sys:auth:teams:create", map[string]any{"name": "writers"})
	bo, _ := u.person(t, "bo")
	cy, _ := u.person(t, "cy")
	for _, id := range []string{bo.ID, cy.ID} {
		must("sys:auth:teams:addMember", map[string]any{"teamId": team["id"], "userId": id})
	}
	must("sys:auth:teams:removeMember", map[string]any{"teamId": team["id"], "userId": bo.ID})
	if n := liveSessions(t, u, bo.ID); n != 0 {
		t.Fatalf("leaving a team left %d of bo's sessions alive", n)
	}
	if n := liveSessions(t, u, cy.ID); n == 0 {
		t.Fatal("removing bo from the team ended cy's sessions")
	}
	must("sys:auth:teams:delete", map[string]any{"id": team["id"]})
	if n := liveSessions(t, u, cy.ID); n != 0 {
		t.Fatalf("deleting a team left %d of its member's sessions alive", n)
	}
	dee, _ := u.person(t, "dee")
	grant := map[string]any{"subjectKind": "user", "subjectId": dee.ID, "role": "viewer", "resourceType": "doc", "resourceId": "1"}
	must("sys:auth:grants:grant", grant)
	must("sys:auth:grants:revoke", grant)
	if n := liveSessions(t, u, dee.ID); n != 0 {
		t.Fatalf("revoking a resource grant left %d of dee's sessions alive", n)
	}
	if p, _ := kernel.PrincipalFrom(root); liveSessions(t, u, p.ID) == 0 {
		t.Fatal("the admin who made the changes lost their own session")
	}
}

func TestGrantingAccessKeepsSessionsButTakesEffectAtOnce(t *testing.T) {
	u := resourceDocApp(t, app.Options{})
	root := u.admin(t, "root")
	ana, asAna := u.person(t, "ana")
	write := func(id string) error {
		_, err := u.call(asAna, "app:doc.write", map[string]any{"id": id})
		return err
	}
	granted := func(what string, name string, req map[string]any, doc string) {
		t.Helper()
		if err := write(doc); fault.CodeOf(err) != fault.CodeDenied {
			t.Fatalf("before %s: %v", what, err)
		}
		if _, err := u.call(root, name, req); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if err := write(doc); err != nil {
			t.Fatalf("%s did not take effect at once: %v", what, err)
		}
		if n := liveSessions(t, u, ana.ID); n == 0 {
			t.Fatalf("%s signed ana out", what)
		}
	}
	granted("a resource grant", "sys:auth:grants:grant", map[string]any{"subjectKind": "user", "subjectId": ana.ID, "role": "editor", "resourceType": "doc", "resourceId": "1"}, "1")
	team, err := u.call(root, "sys:auth:teams:create", map[string]any{"name": "writers"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := u.call(root, "sys:auth:grants:grant", map[string]any{"subjectKind": "team", "subjectId": team["id"], "role": "editor", "resourceType": "doc", "resourceId": "2"}); err != nil {
		t.Fatal(err)
	}
	granted("joining a team", "sys:auth:teams:addMember", map[string]any{"teamId": team["id"], "userId": ana.ID}, "2")
	granted("a role binding", "sys:auth:bindings:grant", map[string]any{"subjectKind": "user", "subjectId": ana.ID, "role": "editor"}, "3")
}

func TestAResourceAdminWithoutMFAIsAskedToStepUpWhenMFAIsRequired(t *testing.T) {
	t.Setenv("SCORIX_WEB_MFA_REQUIRED", "owner")
	u := resourceDocApp(t, app.Options{})
	root := u.admin(t, "root")
	ana, asAna := u.person(t, "ana", "viewer")
	if _, err := u.call(root, "sys:auth:grants:grant", map[string]any{"subjectKind": "user", "subjectId": ana.ID, "role": "owner", "resourceType": "doc", "resourceId": "1"}); err != nil {
		t.Fatal(err)
	}
	pwd := kernel.WithAuthInfo(asAna, kernel.AuthInfo{Amr: []string{"pwd"}, AuthTime: time.Now()})
	_, err := u.call(pwd, "app:doc.share", map[string]any{"id": "1"})
	var fe *fault.Error
	if !errors.As(err, &fe) || fe.Code != fault.CodeStepUp || fe.Details["acr"] != "mfa" || fe.Details["role"] != "owner" {
		t.Fatalf("a call through an MFA-required resource grant without MFA: %#v", err)
	}
	if _, err := u.call(pwd, "app:doc.read", map[string]any{"id": "2"}); err != nil {
		t.Fatalf("a call through a role that needs no MFA was asked to step up: %v", err)
	}
	mfa := kernel.WithAuthInfo(asAna, kernel.AuthInfo{Acr: "mfa", Amr: []string{"pwd", "otp"}, AuthTime: time.Now()})
	if _, err := u.call(mfa, "app:doc.share", map[string]any{"id": "1"}); err != nil {
		t.Fatalf("a call with MFA through the same grant: %v", err)
	}
	got, err := u.call(pwd, "sys:auth:can", map[string]any{"checks": []map[string]string{{"permission": "doc.share", "resourceType": "doc", "resourceId": "1"}}})
	if err != nil || got["results"].([]any)[0] != false {
		t.Fatalf("can before step-up: %v %v", got, err)
	}
}
