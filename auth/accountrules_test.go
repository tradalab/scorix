package auth

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tradalab/scorix/app"
	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/internal/ipc"
	"github.com/tradalab/scorix/kernel"
)

func helpdeskApp(t *testing.T) userApp {
	t.Helper()
	roles := append([]authz.Role{
		{Name: "accounts", Permissions: []string{app.PermUsersManage, app.PermSessionsRevoke}},
		{Name: "sessions", Permissions: []string{app.PermSessionsRevoke}},
	}, docRoles...)
	return bootWith(t, filepath.Join(t.TempDir(), "app.db"), app.Options{Authz: app.Authz{Roles: roles, Superuser: "admin"}}, func(a *appAuth) {
		for _, perm := range []string{"doc.read", "doc.write", "doc.share"} {
			name := "app:" + perm
			a.Command(name, func(context.Context, json.RawMessage, ipc.Stream) (any, error) { return nil, nil })
			a.Rule(name, kernel.Rule{Permission: perm, Effect: kernel.EffectMutating, Resource: kernel.ResourceRef{Type: "doc", Field: "id"}})
		}
	})
}

func (u userApp) must(t *testing.T, ctx context.Context, name string, req map[string]any) map[string]any {
	t.Helper()
	out, err := u.call(ctx, name, req)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return out
}

func TestActingAsAUserNeedsEveryGrantTheyAndTheirTeamsHold(t *testing.T) {
	u := helpdeskApp(t)
	root := u.admin(t, "root")
	_, op := u.person(t, "olga", "accounts")
	on := func(kind string, id any, role, doc string) map[string]any {
		return map[string]any{"subjectKind": kind, "subjectId": id, "role": role, "resourceType": "doc", "resourceId": doc}
	}
	holder := func(login string) string {
		ana, _ := u.person(t, login)
		return ana.ID
	}
	direct, member, past, plain := holder("direct"), holder("member"), holder("past"), holder("plain")
	u.must(t, root, "sys:auth:grants:grant", on("user", direct, "owner", "1"))
	team := u.must(t, root, "sys:auth:teams:create", map[string]any{"name": "writers"})["id"]
	u.must(t, root, "sys:auth:grants:grant", on("team", team, "owner", "2"))
	u.must(t, root, "sys:auth:teams:addMember", map[string]any{"teamId": team, "userId": member})
	if err := u.web().grants.Grant(t.Context(), authz.Tuple{Subject: authz.Entity{Type: "user", ID: past}, Relation: "owner",
		Resource: authz.Entity{Type: "doc", ID: "3"}, Expires: time.Now().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	bot := u.must(t, root, "sys:auth:users:create", map[string]any{"login": "bot", "kind": "service"})["id"]
	u.must(t, root, "sys:auth:grants:grant", on("user", bot, "owner", "4"))

	actAs := func(id any) map[string]map[string]any {
		return map[string]map[string]any{
			"sys:auth:users:resetPassword": {"id": id},
			"sys:auth:users:resetMfa":      {"userId": id},
			"sys:auth:users:link":          {"id": id, "source": "oidc:https://idp.example", "subject": "x"},
			"sys:auth:users:update":        {"id": id, "email": "mine@corp.example"},
			"sys:auth:users:delete":        {"id": id},
		}
	}
	for who, id := range map[string]string{"a user holding a grant": direct, "a member of a team holding one": member} {
		for name, req := range actAs(id) {
			if _, err := u.call(op, name, req); fault.CodeOf(err) != fault.CodeDenied {
				t.Errorf("%s on %s: %v, want denied", name, who, err)
			}
		}
		u.must(t, op, "sys:auth:users:update", map[string]any{"id": id, "name": "Ana"})
	}
	expires := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	if _, err := u.call(op, "sys:auth:users:tokens:create", map[string]any{"userId": bot, "name": "ci", "expires": expires}); fault.CodeOf(err) != fault.CodeDenied {
		t.Errorf("a token of a service account holding a grant: %v, want denied", err)
	}
	for _, id := range []string{past, plain} {
		u.must(t, op, "sys:auth:users:resetPassword", map[string]any{"id": id})
	}

	u.must(t, op, "sys:auth:users:revokeSessions", map[string]any{"userId": direct})
	u.must(t, op, "sys:auth:users:tokens:revoke", map[string]any{"userId": bot, "all": true})
	u.must(t, op, "sys:auth:users:disable", map[string]any{"id": direct})
	if _, err := u.call(op, "sys:auth:users:disable", map[string]any{"id": direct, "disabled": false}); fault.CodeOf(err) != fault.CodeDenied {
		t.Errorf("enabling a user holding a grant: %v, want denied", err)
	}
}

func TestASessionsOnlyRoleEndsAnyonesSessionsButAnAdmins(t *testing.T) {
	u := helpdeskApp(t)
	u.admin(t, "root")
	boss, _ := u.person(t, "boss", "admin")
	ana, _ := u.person(t, "ana", "editor")
	_, desk := u.person(t, "desk", "sessions")
	u.must(t, desk, "sys:auth:users:revokeSessions", map[string]any{"userId": ana.ID})
	if _, err := u.call(desk, "sys:auth:users:revokeSessions", map[string]any{"userId": boss.ID}); fault.CodeOf(err) != fault.CodeDenied {
		t.Fatalf("a sessions-only role ended an admin's sessions: %v", err)
	}
}

func TestAnUndeclaredRoleNameIsRefusedWhereverRolesAreGiven(t *testing.T) {
	u := helpdeskApp(t)
	root := u.admin(t, "root")
	ana, _ := u.person(t, "ana", "viewer")
	for name, req := range map[string]map[string]any{
		"sys:auth:users:create": {"login": "eve", "password": strongPassword, "roles": []string{"vewer"}},
		"sys:auth:users:invite": {"login": "eve", "roles": []string{"vewer"}},
		"sys:auth:users:update": {"id": ana.ID, "roles": map[string]any{"roles": []string{"viewer", "vewer"}}},
	} {
		if _, err := u.call(root, name, req); fault.CodeOf(err) != fault.CodeInvalid || !strings.Contains(err.Error(), "vewer") {
			t.Errorf("%s with a misspelt role: %v, want invalid naming it", name, err)
		}
	}
	if err := u.web().stores.Bindings.Bind(t.Context(), identity.RoleBinding{SubjectKind: identity.SubjectUser, SubjectID: ana.ID, Role: "retired"}); err != nil {
		t.Fatal(err)
	}
	u.must(t, root, "sys:auth:users:update", map[string]any{"id": ana.ID, "roles": map[string]any{"roles": []string{"retired", "editor"}}})
}

func TestTheAuditRowOfACreateAnInviteAndADeleteNamesTheUser(t *testing.T) {
	u := helpdeskApp(t)
	root := u.admin(t, "root")
	eve := u.must(t, root, "sys:auth:users:create", map[string]any{"login": "eve", "password": strongPassword})["id"]
	u.must(t, root, "sys:auth:users:invite", map[string]any{"login": "guest"})
	u.must(t, root, "sys:auth:users:update", map[string]any{"id": eve, "login": "eva"})
	u.must(t, root, "sys:auth:users:delete", map[string]any{"id": eve})
	for name, want := range map[string]struct{ kind, id, login string }{
		"sys:auth:users:create": {identity.AuditTargetUser, eve.(string), "eve"},
		"sys:auth:users:invite": {"invite", "", "guest"},
		"sys:auth:users:delete": {identity.AuditTargetUser, eve.(string), "eva"},
	} {
		page := u.must(t, root, "sys:auth:audit:list", map[string]any{"procedure": name, "targetLogin": want.login})
		rows := allowed(page)
		if len(rows) != 1 || rows[0]["targetKind"] != want.kind || rows[0]["targetLogin"] != want.login || rows[0]["targetId"] != want.id {
			t.Errorf("%s: rows %v, want target %+v", name, rows, want)
		}
	}
}

func TestAServiceAccountNeverSignsInAndTakesNoCredentialButTokens(t *testing.T) {
	u := helpdeskApp(t)
	root := u.admin(t, "root")
	if _, err := u.call(root, "sys:auth:users:create", map[string]any{"login": "bad", "kind": "service", "password": strongPassword}); fault.CodeOf(err) != fault.CodeInvalid {
		t.Errorf("a service account made with a password: %v", err)
	}
	id := u.must(t, root, "sys:auth:users:create", map[string]any{"login": "bot", "kind": "service"})["id"].(string)
	for name, req := range map[string]map[string]any{
		"sys:auth:users:resetPassword": {"id": id},
		"sys:auth:users:link":          {"id": id, "source": "oidc:https://idp.example", "subject": "x"},
	} {
		if _, err := u.call(root, name, req); fault.CodeOf(err) != fault.CodeFailedPrecondition {
			t.Errorf("%s on a service account: %v, want failed precondition", name, err)
		}
	}
	asBot := kernel.WithAuthInfo(caller(context.Background(), kernel.ViaWebSocket, kernel.Principal{Kind: kernel.Service, ID: id}), kernel.AuthInfo{AuthTime: time.Now()})
	if _, err := u.call(asBot, "sys:auth:me:mfa:enroll", map[string]any{}); fault.CodeOf(err) != fault.CodeFailedPrecondition {
		t.Errorf("a service account enrolling a second factor: %v", err)
	}
}

func TestTheUserExportCarriesWhenABindingEnds(t *testing.T) {
	u := helpdeskApp(t)
	root := u.admin(t, "root")
	ana, _ := u.person(t, "ana")
	at := time.Now().Add(48 * time.Hour).UTC().Truncate(time.Second)
	u.must(t, root, "sys:auth:bindings:grant", map[string]any{"subjectKind": "user", "subjectId": ana.ID, "role": "viewer", "expiresAt": at.Format(time.RFC3339)})
	out, err := json.Marshal(u.must(t, root, "sys:auth:users:export", map[string]any{"id": ana.ID}))
	if err != nil || !strings.Contains(string(out), at.Format(time.RFC3339)) {
		t.Fatalf("the export lacks the binding's end %s: %s %v", at.Format(time.RFC3339), out, err)
	}
}

func TestDeletingATeamTakesItsGrantsAway(t *testing.T) {
	u := helpdeskApp(t)
	root := u.admin(t, "root")
	team := u.must(t, root, "sys:auth:teams:create", map[string]any{"name": "writers"})["id"].(string)
	u.must(t, root, "sys:auth:grants:grant", map[string]any{"subjectKind": "team", "subjectId": team, "role": "owner", "resourceType": "doc", "resourceId": "1"})
	u.must(t, root, "sys:auth:teams:delete", map[string]any{"id": team})
	left, _, err := u.web().grants.Tuples(t.Context(), authz.TupleQuery{Subject: authz.Entity{Type: "team", ID: team}})
	if err != nil || len(left) != 0 {
		t.Fatalf("a deleted team still holds %v, %v", left, err)
	}
}
