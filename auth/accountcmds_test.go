package auth

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tradalab/scorix/app"
	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/fault"
)

func (u userApp) userID(t *testing.T, login string) string {
	t.Helper()
	got, err := u.web().dir.ByLogin(context.Background(), login)
	if err != nil {
		t.Fatal(err)
	}
	return got.ID
}

func TestAnAdminCannotDisableThemself(t *testing.T) {
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	root := u.admin(t, "root")
	u.admin(t, "bo")
	id := u.userID(t, "root")
	if _, err := u.call(root, "sys:auth:users:disable", map[string]any{"id": id}); fault.CodeOf(err) != fault.CodeFailedPrecondition {
		t.Fatalf("an admin disabled themself: %v", err)
	}
	if _, err := u.call(root, "sys:auth:users:delete", map[string]any{"id": id}); fault.CodeOf(err) != fault.CodeFailedPrecondition {
		t.Fatalf("an admin deleted themself: %v", err)
	}
	if got, _ := u.web().dir.Get(context.Background(), id); got.Disabled {
		t.Fatal("the admin is disabled")
	}
	if _, err := u.call(root, "sys:auth:users:disable", map[string]any{"id": u.userID(t, "bo")}); err != nil {
		t.Fatalf("disabling another admin: %v", err)
	}
	if _, err := u.call(root, "sys:auth:users:update", map[string]any{"id": id, "roles": map[string]any{"roles": []string{}}}); fault.CodeOf(err) != fault.CodeFailedPrecondition {
		t.Fatalf("the last enabled admin was demoted: %v", err)
	}
}

func TestAnAdminPasswordOrMFAResetRevokesTokensUnlessKept(t *testing.T) {
	ctx := context.Background()
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	root := u.admin(t, "root")
	ana, _ := u.person(t, "ana")
	issue := func() string {
		t.Helper()
		text, _, err := u.web().pats.Issue(ctx, defaultTokenPrefix, ana.ID, "ci", []string{"*"}, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		return text
	}
	token := issue()
	got, err := u.call(root, "sys:auth:users:resetPassword", map[string]any{"id": ana.ID})
	if err != nil || got["revokedTokens"] != float64(1) {
		t.Fatalf("resetPassword = %v %v", got, err)
	}
	if _, err := u.bearer(t, token); fault.CodeOf(err) != fault.CodeUnauthenticated {
		t.Fatalf("a token outlived an admin password reset: %v", err)
	}
	token = issue()
	if got, err := u.call(root, "sys:auth:users:resetPassword", map[string]any{"id": ana.ID, "keepTokens": true}); err != nil || got["revokedTokens"] != float64(0) {
		t.Fatalf("resetPassword keeping tokens = %v %v", got, err)
	}
	if _, err := u.bearer(t, token); err != nil {
		t.Fatalf("keepTokens lost the token: %v", err)
	}
	if got, err := u.call(root, "sys:auth:users:resetMfa", map[string]any{"userId": ana.ID}); err != nil || got["revokedTokens"] != float64(1) {
		t.Fatalf("resetMfa = %v %v", got, err)
	}
	if _, err := u.bearer(t, token); fault.CodeOf(err) != fault.CodeUnauthenticated {
		t.Fatalf("a token outlived an admin MFA reset: %v", err)
	}
	token = issue()
	if _, err := u.call(root, "sys:auth:users:tokens:revoke", map[string]any{"userId": ana.ID, "all": true}); err != nil {
		t.Fatal(err)
	}
	if _, err := u.bearer(t, token); fault.CodeOf(err) != fault.CodeUnauthenticated {
		t.Fatalf("an admin revoked every token and one still works: %v", err)
	}
	rule := u.ruleOf("sys:auth:users:tokens:revoke")
	if !rule.Audit || rule.MaxAge != DefaultLifetimes.AdminMaxAge || rule.Permission != app.PermUsersManage {
		t.Fatalf("users:tokens:revoke rule = %+v", rule)
	}
}

func TestAnAdminCanIssueATokenOnlyToAServiceAccount(t *testing.T) {
	t.Setenv("SCORIX_TOKEN_MAX_DAYS", "30")
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	root := u.admin(t, "root")
	ana, asAna := u.person(t, "ana")
	bot, err := u.call(root, "sys:auth:users:create", map[string]any{"login": "bot", "kind": "service", "roles": []string{"admin"}})
	if err != nil {
		t.Fatal(err)
	}
	near := time.Now().Add(10 * 24 * time.Hour).UTC().Format(time.RFC3339)
	if _, err := u.call(root, "sys:auth:users:tokens:create", map[string]any{"userId": ana.ID, "name": "ci", "expires": near}); fault.CodeOf(err) != fault.CodeFailedPrecondition {
		t.Fatalf("an admin issued a token to a person: %v", err)
	}
	far := time.Now().Add(31 * 24 * time.Hour).UTC().Format(time.RFC3339)
	if _, err := u.call(root, "sys:auth:users:tokens:create", map[string]any{"userId": bot["id"], "name": "ci", "expires": far}); fault.CodeOf(err) != fault.CodeInvalid {
		t.Fatalf("a token past SCORIX_TOKEN_MAX_DAYS: %v", err)
	}
	if _, err := u.call(asAna, "sys:auth:users:tokens:create", map[string]any{"userId": bot["id"], "name": "ci", "expires": near}); fault.CodeOf(err) != fault.CodeDenied {
		t.Fatalf("a non-admin issued a service token: %v", err)
	}
	made, err := u.call(root, "sys:auth:users:tokens:create", map[string]any{"userId": bot["id"], "name": "ci", "expires": near})
	if err != nil || !strings.HasPrefix(made["token"].(string), defaultTokenPrefix+"_") {
		t.Fatalf("create = %v %v", made, err)
	}
	if _, err := u.bearer(t, made["token"].(string)); err != nil {
		t.Fatalf("the service token does not sign in: %v", err)
	}
	info := made["info"].(map[string]any)
	if _, err := u.call(root, "sys:auth:users:tokens:revoke", map[string]any{"userId": ana.ID, "tokenId": info["id"]}); fault.CodeOf(err) != fault.CodeNotFound {
		t.Fatalf("revoking a token under another user: %v", err)
	}
	if got, err := u.call(root, "sys:auth:users:tokens:revoke", map[string]any{"userId": bot["id"], "tokenId": info["id"]}); err != nil || got["revoked"] != float64(1) {
		t.Fatalf("revoke = %v %v", got, err)
	}
	if _, err := u.bearer(t, made["token"].(string)); fault.CodeOf(err) != fault.CodeUnauthenticated {
		t.Fatalf("a revoked service token still works: %v", err)
	}
}

func TestTheCLIIssuesATokenOnlyToAServiceAccount(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "app.db")
	cli := func(args ...string) (int, string) {
		t.Helper()
		a, err := newApp(app.Options{URL: "scorix://app/index.html"})
		if err != nil {
			t.Fatal(err)
		}
		a.SetModuleConfig("sqlx", map[string]any{"dsn": dsn})
		useSQL(a)
		var out, errb bytes.Buffer
		code := a.runCLI(args, cliIO{in: strings.NewReader(strongPassword + "\n"), out: &out, err: &errb})
		return code, out.String() + errb.String()
	}
	if code, out := cli("admin", "create", "root"); code != app.ExitOK {
		t.Fatalf("create: %d %s", code, out)
	}
	if code, out := cli("admin", "create-token", "root", "ci"); code != app.ExitUsage || !strings.Contains(out, "service accounts") {
		t.Fatalf("a token for a person: %d %s", code, out)
	}
	running := bootUsers(t, dsn)
	if _, err := identity.NewServiceAccount(context.Background(), running.web().dir, "bot", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	running.ts.Close()
	running.stopModules()
	code, out := cli("admin", "create-token", "bot", "ci")
	if code != app.ExitOK || !strings.HasPrefix(out, defaultTokenPrefix+"_") {
		t.Fatalf("a token for a service account: %d %s", code, out)
	}
}

func TestAnIdPUserCannotBeGivenALocalPassword(t *testing.T) {
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	root := u.admin(t, "root")
	idp, err := u.web().login.Accounts().Create(context.Background(), identity.User{Login: "ana@corp.example", Source: "oidc:https://idp.example"}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := u.call(root, "sys:auth:users:resetPassword", map[string]any{"id": idp.ID}); fault.CodeOf(err) != fault.CodeFailedPrecondition {
		t.Fatalf("an IdP user got a local password: %v", err)
	}
	if _, err := u.web().dir.Password(context.Background(), idp.ID); err == nil {
		t.Fatal("the IdP user has a password")
	}
}

func TestAuditStillNamesADeletedActor(t *testing.T) {
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	root := u.admin(t, "root")
	ana, asAna := u.person(t, "ana", "admin")
	if _, err := u.call(asAna, "sys:auth:users:invite", map[string]any{"login": "newcomer"}); err != nil {
		t.Fatal(err)
	}
	if _, err := u.call(root, "sys:auth:users:delete", map[string]any{"id": ana.ID}); err != nil {
		t.Fatal(err)
	}
	got, err := u.call(root, "sys:auth:audit:list", map[string]any{"actorLogin": "ana", "procedure": "sys:auth:users:invite"})
	if err != nil {
		t.Fatal(err)
	}
	entries, _ := got["entries"].([]any)
	if len(entries) == 0 {
		t.Fatalf("audit by the deleted actor's login = %v", got)
	}
	for _, r := range entries {
		if e := r.(map[string]any); e["actorLogin"] != "ana" || e["actorId"] != ana.ID {
			t.Fatalf("the record lost its actor: %v", e)
		}
	}
	mine, err := u.call(root, "sys:auth:audit:list", map[string]any{"actorLogin": "root"})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range mine["entries"].([]any) {
		if r.(map[string]any)["actorLogin"] != "root" {
			t.Fatalf("a record of another actor under root's login: %v", r)
		}
	}
	if len(mine["entries"].([]any)) == 0 {
		t.Fatal("root's own records are not found by login")
	}
}

func TestInvitesAreListedAndRevokedByAnAdmin(t *testing.T) {
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	root := u.admin(t, "root")
	_, asAna := u.person(t, "ana")
	made, err := u.call(root, "sys:auth:users:invite", map[string]any{"login": "newcomer", "roles": []string{"admin"}})
	if err != nil {
		t.Fatal(err)
	}
	list, err := u.call(root, "sys:auth:invites:list", map[string]any{})
	invites, _ := list["invites"].([]any)
	if err != nil || len(invites) != 1 || invites[0].(map[string]any)["login"] != "newcomer" || strings.Contains(mustJSON(list), strings.TrimPrefix(made["link"].(string), "/auth/invite#")) {
		t.Fatalf("invites:list = %v %v", list, err)
	}
	if _, err := u.call(asAna, "sys:auth:invites:list", map[string]any{}); fault.CodeOf(err) != fault.CodeDenied {
		t.Fatalf("a non-admin listed invites: %v", err)
	}
	id := invites[0].(map[string]any)["id"]
	if _, err := u.call(root, "sys:auth:invites:revoke", map[string]any{"id": id}); err != nil {
		t.Fatal(err)
	}
	if _, err := u.call(root, "sys:auth:invites:revoke", map[string]any{"id": id}); fault.CodeOf(err) != fault.CodeNotFound {
		t.Fatalf("revoking twice: %v", err)
	}
	token := strings.TrimPrefix(made["link"].(string), "/auth/invite#")
	if _, err := u.web().login.Accounts().Accept(context.Background(), token, "a brand new passphrase"); err == nil {
		t.Fatal("a revoked invite was accepted")
	}
	if list, _ := u.call(root, "sys:auth:invites:list", map[string]any{}); len(list["invites"].([]any)) != 0 {
		t.Fatalf("after revoke: %v", list)
	}
}

func TestADeletedIdPUserStaysBlockedUntilAnAdminUnblocksIt(t *testing.T) {
	ctx := context.Background()
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	root := u.admin(t, "root")
	idp, err := u.web().login.Accounts().Create(ctx, identity.User{Login: "ana@corp.example", Source: "oidc:https://idp.example"}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := u.web().dir.Link(ctx, idp.ID, "oidc:https://idp.example", "sub-ana"); err != nil {
		t.Fatal(err)
	}
	if _, err := u.call(root, "sys:auth:users:delete", map[string]any{"id": idp.ID}); err != nil {
		t.Fatal(err)
	}
	got, err := u.call(root, "sys:auth:users:blocked", map[string]any{})
	blocked, _ := got["blocked"].([]any)
	if err != nil || len(blocked) != 1 || blocked[0].(map[string]any)["subject"] != "sub-ana" || blocked[0].(map[string]any)["login"] != "ana@corp.example" {
		t.Fatalf("users:blocked = %v %v", got, err)
	}
	req := map[string]any{"source": "oidc:https://idp.example", "subject": "sub-ana"}
	if _, err := u.call(root, "sys:auth:users:unblock", req); err != nil {
		t.Fatal(err)
	}
	if _, err := u.call(root, "sys:auth:users:unblock", req); fault.CodeOf(err) != fault.CodeNotFound {
		t.Fatalf("unblocking twice: %v", err)
	}
}

func TestRevokingTheLastAdminsBindingOrTeamIsRefused(t *testing.T) {
	ctx := context.Background()
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	root := u.admin(t, "root")
	ana, _ := u.person(t, "ana")
	rootID := u.userID(t, "root")
	if _, err := u.call(root, "sys:auth:bindings:revoke", map[string]any{"subjectKind": "user", "subjectId": rootID, "role": "admin"}); fault.CodeOf(err) != fault.CodeFailedPrecondition {
		t.Fatalf("the last admin's binding was revoked: %v", err)
	}
	team, err := u.call(root, "sys:auth:teams:create", map[string]any{"name": "ops"})
	if err != nil {
		t.Fatal(err)
	}
	for _, call := range []struct {
		name string
		req  map[string]any
	}{
		{"sys:auth:teams:addMember", map[string]any{"teamId": team["id"], "userId": ana.ID}},
		{"sys:auth:bindings:grant", map[string]any{"subjectKind": "team", "subjectId": team["id"], "role": "admin"}},
		{"sys:auth:bindings:revoke", map[string]any{"subjectKind": "user", "subjectId": rootID, "role": "admin"}},
	} {
		if _, err := u.call(root, call.name, call.req); err != nil {
			t.Fatalf("%s: %v", call.name, err)
		}
	}
	b := u.browser(t)
	u.signIn(t, b, "ana", strongPassword)
	anaCtx := asSession(u.session(t, b))
	if _, err := u.call(anaCtx, "sys:auth:teams:removeMember", map[string]any{"teamId": team["id"], "userId": ana.ID}); fault.CodeOf(err) != fault.CodeFailedPrecondition {
		t.Fatalf("the last admin left the admin team: %v", err)
	}
	if _, err := u.call(anaCtx, "sys:auth:teams:delete", map[string]any{"id": team["id"]}); fault.CodeOf(err) != fault.CodeFailedPrecondition {
		t.Fatalf("the last admin team was deleted: %v", err)
	}
	if roles, _ := u.web().stores.Bindings.RolesOf(ctx, ana.ID); len(roles) != 1 {
		t.Fatalf("ana's roles = %v", roles)
	}
}

func TestAnExpiryOnTheLastAdminsBindingIsRefused(t *testing.T) {
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	root := u.admin(t, "root")
	rootID := u.userID(t, "root")
	soon := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	grant := map[string]any{"subjectKind": "user", "subjectId": rootID, "role": "admin", "expiresAt": soon}
	if _, err := u.call(root, "sys:auth:bindings:grant", grant); fault.CodeOf(err) != fault.CodeFailedPrecondition {
		t.Fatalf("the last admin's binding was given an expiry: %v", err)
	}
	bs, err := u.web().stores.Bindings.Bindings(context.Background(), identity.SubjectUser, rootID)
	if err != nil || len(bs) != 1 || !bs[0].Expires.IsZero() {
		t.Fatalf("root's bindings after the refusal: %+v %v", bs, err)
	}
	ana, _ := u.person(t, "ana", "admin")
	grant["subjectId"] = ana.ID
	if _, err := u.call(root, "sys:auth:bindings:grant", grant); err != nil {
		t.Fatalf("an expiry on one of two admins' bindings: %v", err)
	}
}
