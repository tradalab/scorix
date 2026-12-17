package auth

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tradalab/scorix/app"
	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
)

func TestSignInHistoryPagesOnTheServerForAdminsAndOwners(t *testing.T) {
	u := bootWith(t, filepath.Join(t.TempDir(), "app.db"), app.Options{}, nil)
	root := u.admin(t, "root")
	ana, anaCtx := u.person(t, "ana")
	u.signIn(t, u.browser(t), "ana", "wrong wrong wrong")
	u.signIn(t, u.browser(t), "ana", "wrong wrong wrong")
	page, err := u.call(root, "sys:auth:users:signins", map[string]any{"userId": ana.ID, "limit": 2})
	if err != nil {
		t.Fatal(err)
	}
	entries, _ := page["signIns"].([]any)
	next, _ := page["nextCursor"].(string)
	if len(entries) != 2 || next == "" {
		t.Fatalf("first page = %v", page)
	}
	first := entries[0].(map[string]any)
	if first["result"] != "failed" || first["ip"] != "127.0.0.1" || !strings.HasPrefix(first["userAgent"].(string), "Go-http-client") {
		t.Fatalf("newest attempt = %v", first)
	}
	rest, err := u.call(root, "sys:auth:users:signins", map[string]any{"userId": ana.ID, "limit": 2, "cursor": next})
	if err != nil {
		t.Fatal(err)
	}
	last, _ := rest["signIns"].([]any)
	if len(last) != 1 || last[0].(map[string]any)["result"] != "succeeded" || rest["nextCursor"] != "" {
		t.Fatalf("last page = %v", rest)
	}
	if methods, _ := last[0].(map[string]any)["methods"].([]any); len(methods) != 1 || methods[0] != "pwd" {
		t.Fatalf("methods = %v", last[0])
	}
	mine, err := u.call(anaCtx, "sys:auth:me:signins", map[string]any{})
	if err != nil || len(mine["signIns"].([]any)) != 3 {
		t.Fatalf("ana's own history = %v %v", mine, err)
	}
	if _, err := u.call(anaCtx, "sys:auth:users:signins", map[string]any{"userId": ana.ID}); fault.CodeOf(err) != fault.CodeDenied {
		t.Fatalf("a non-admin read another history: %v", err)
	}
	got, err := u.call(root, "sys:auth:users:get", map[string]any{"id": ana.ID})
	if err != nil || got["lastSignIn"] == nil {
		t.Fatalf("users:get lacks lastSignIn: %v %v", got, err)
	}
}

func TestAdminLifecycleActionsAreAuditedAndAskForARecentSignIn(t *testing.T) {
	u := bootWith(t, filepath.Join(t.TempDir(), "app.db"), app.Options{}, nil)
	root := u.admin(t, "root")
	ana, _ := u.person(t, "ana")
	u.failUntilThrottledForMinutes(t, "ana")
	if code := u.signIn(t, u.browser(t), "ana", strongPassword); code != 429 {
		t.Fatalf("after six failures: %d", code)
	}
	if _, err := u.call(root, "sys:auth:users:clearThrottle", map[string]any{"userId": ana.ID}); err != nil {
		t.Fatal(err)
	}
	b := u.browser(t)
	if code := u.signIn(t, b, "ana", strongPassword); code != 200 {
		t.Fatalf("after clearThrottle: %d", code)
	}
	if _, err := u.call(root, "sys:auth:users:resetMfa", map[string]any{"userId": ana.ID}); err != nil {
		t.Fatal(err)
	}
	if live, _ := u.web().sessions.Of(context.Background(), kernel.Principal{Kind: kernel.User, ID: ana.ID}); len(live) != 0 {
		t.Fatalf("%d sessions outlived resetMfa", len(live))
	}
	expires := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	got, err := u.call(root, "sys:auth:users:update", map[string]any{"id": ana.ID, "mustChange": true, "expiresAt": expires})
	if err != nil || got["mustChange"] != true || got["expiresAt"] != expires {
		t.Fatalf("update = %v %v", got, err)
	}
	if _, err := u.call(root, "sys:auth:users:update", map[string]any{"id": ana.ID, "noExpiry": true, "expiresAt": expires}); fault.CodeOf(err) != fault.CodeInvalid {
		t.Fatalf("expiresAt with noExpiry: %v", err)
	}
	if got, _ := u.call(root, "sys:auth:users:update", map[string]any{"id": ana.ID, "noExpiry": true}); got["expiresAt"] != nil {
		t.Fatalf("noExpiry kept %v", got["expiresAt"])
	}
	for _, name := range []string{"sys:auth:users:resetMfa", "sys:auth:users:clearThrottle", "sys:auth:me:profile:update"} {
		rule := u.ruleOf(name)
		if !rule.Audit || rule.MaxAge == 0 || rule.Agent != kernel.AgentDeny {
			t.Errorf("%s rule = %+v", name, rule)
		}
	}
	audited := map[string]bool{}
	for _, a := range *u.audits {
		audited[a.Procedure] = true
	}
	for _, name := range []string{"sys:auth:users:resetMfa", "sys:auth:users:clearThrottle", "sys:auth:users:update"} {
		if !audited[name] {
			t.Errorf("%s left no audit record", name)
		}
	}
}

func TestATokenMustExpireWithinTheConfiguredCap(t *testing.T) {
	t.Setenv("SCORIX_TOKEN_MAX_DAYS", "30")
	u := bootWith(t, filepath.Join(t.TempDir(), "app.db"), app.Options{}, nil)
	_, ana := u.person(t, "ana", "admin")
	capped, err := u.call(ana, "sys:auth:tokens:create", map[string]any{"name": "ci"})
	if err != nil {
		t.Fatalf("a token without expiry: %v", err)
	}
	if exp, _ := time.Parse(time.RFC3339Nano, capped["info"].(map[string]any)["expires"].(string)); exp.Before(time.Now().Add(29*24*time.Hour)) || exp.After(time.Now().Add(30*24*time.Hour)) {
		t.Fatalf("a token without expiry expires %v, want the 30-day cap", capped["info"])
	}
	far := time.Now().Add(31 * 24 * time.Hour).UTC().Format(time.RFC3339)
	if _, err := u.call(ana, "sys:auth:tokens:create", map[string]any{"name": "ci", "expires": far}); fault.CodeOf(err) != fault.CodeInvalid {
		t.Fatalf("a token past the cap: %v", err)
	}
	near := time.Now().Add(10 * 24 * time.Hour).UTC().Format(time.RFC3339)
	if _, err := u.call(ana, "sys:auth:tokens:create", map[string]any{"name": "ci", "expires": near}); err != nil {
		t.Fatalf("a token within the cap: %v", err)
	}
}

func TestAPersonEditsTheirOwnProfile(t *testing.T) {
	u := bootWith(t, filepath.Join(t.TempDir(), "app.db"), app.Options{}, nil)
	_, ana := u.person(t, "ana")
	if _, err := u.call(ana, "sys:auth:me:profile:update", map[string]any{"locale": "not a tag!"}); fault.CodeOf(err) != fault.CodeInvalid {
		t.Fatalf("a bad locale: %v", err)
	}
	if _, err := u.call(ana, "sys:auth:me:profile:update", map[string]any{"zoneinfo": "Mars/Base"}); fault.CodeOf(err) != fault.CodeInvalid {
		t.Fatalf("a bad zone: %v", err)
	}
	got, err := u.call(ana, "sys:auth:me:profile:update", map[string]any{"name": "Ana", "email": "ana@example.com", "locale": "vi_VN", "zoneinfo": "Asia/Ho_Chi_Minh"})
	if err != nil || got["name"] != "Ana" || got["locale"] != "vi-VN" || got["zoneinfo"] != "Asia/Ho_Chi_Minh" || got["emailVerified"] != false || got["managed"] != false {
		t.Fatalf("profile:update = %v %v", got, err)
	}
	if again, err := u.call(ana, "sys:auth:me:profile:get", nil); err != nil || again["email"] != "ana@example.com" {
		t.Fatalf("profile:get = %v %v", again, err)
	}
}

func TestLifecycleOptionsRefuseWhatTheyCannotRead(t *testing.T) {
	for _, env := range []map[string]string{
		{"SCORIX_WEB_DORMANT_DAYS": "ninety"},
		{"SCORIX_WEB_DORMANT_DAYS": "-1"},
		{"SCORIX_TOKEN_MAX_DAYS": "1.5"},
		{"SCORIX_WEB_OIDC_MAX_AGE_DAYS": "a week"},
		{"SCORIX_PASSWORD_BREACH_CHECK": "pwned"},
	} {
		if _, err := webAuthFrom(func(k string) string { return env[k] }, nil); err == nil {
			t.Errorf("%v was taken", env)
		}
	}
	c, err := webAuthFrom(func(k string) string {
		return map[string]string{"SCORIX_WEB_DORMANT_DAYS": "90", "SCORIX_TOKEN_MAX_DAYS": "30", "SCORIX_PASSWORD_BREACH_CHECK": "hibp", "SCORIX_WEB_OIDC_MAX_AGE_DAYS": "7"}[k]
	}, nil)
	got := lifecycleOf(c)
	if err != nil || got.dormant != 90*day || got.tokenMax != 30*day || got.breaches == nil || got.idpMaxAge != 7*day {
		t.Fatalf("webAuthFrom = %+v %v", got, err)
	}
	none, _ := webAuthFrom(func(string) string { return "" }, nil)
	if off := lifecycleOf(none); off.dormant != 0 || off.idpMaxAge != 0 || off.breaches != nil {
		t.Fatalf("defaults = %+v, want everything off", off)
	}
}

func TestAccessTokensAreCappedAtAYearUnlessTokenMaxDaysIsZero(t *testing.T) {
	unset, _ := webAuthFrom(func(string) string { return "" }, nil)
	if got := lifecycleOf(unset).tokenMax; got != 365*day {
		t.Fatalf("token cap with SCORIX_TOKEN_MAX_DAYS unset = %v, want 365 days", got)
	}
	zero, _ := webAuthFrom(func(k string) string { return map[string]string{"SCORIX_TOKEN_MAX_DAYS": "0"}[k] }, nil)
	if lifecycleOf(zero).tokenMax != 0 {
		t.Fatal("SCORIX_TOKEN_MAX_DAYS=0 still caps access tokens")
	}
}
