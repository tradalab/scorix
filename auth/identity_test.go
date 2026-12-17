package auth

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/tradalab/scorix/app"
	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/events"
	"github.com/tradalab/scorix/auth/identity/totp"
	"github.com/tradalab/scorix/auth/internal/web"
	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/internal/ipc"
	"github.com/tradalab/scorix/kernel"
)

func masterKey(t *testing.T) {
	t.Helper()
	var k [32]byte
	_, _ = rand.Read(k[:])
	t.Setenv("SCORIX_MASTER_KEY", base64.StdEncoding.EncodeToString(k[:]))
}

func bootWith(t *testing.T, dsn string, opts app.Options, setup func(*appAuth)) userApp {
	t.Helper()
	return bootWithAuth(t, dsn, opts, Options{}, setup)
}

func bootWithAuth(t *testing.T, dsn string, opts app.Options, ao Options, setup func(*appAuth)) userApp {
	t.Helper()
	masterKey(t)
	t.Setenv("SCORIX_WEB_LOCAL", "1")
	t.Setenv("SCORIX_WEB_SESSIONS", "")
	audits := &[]kernel.Audit{}
	var mu sync.Mutex
	opts.URL = "scorix://app/index.html"
	opts.Audit = func(_ context.Context, r kernel.Audit) {
		mu.Lock()
		*audits = append(*audits, r)
		mu.Unlock()
	}
	a, err := newAppWith(opts, ao)
	if err != nil {
		t.Fatal(err)
	}
	a.Serve("scorix", fstest.MapFS{"index.html": {Data: []byte("<html></html>")}})
	a.SetModuleConfig("sqlx", map[string]any{"dsn": dsn})
	useSQL(a)
	if setup != nil {
		setup(a)
	}
	ts := httptest.NewServer(a.Handler())
	t.Cleanup(func() {
		ts.Close()
		a.stopModules()
	})
	if err := a.authFailure(); err != nil {
		t.Fatal(err)
	}
	return userApp{appAuth: a, ts: ts, audits: audits}
}

func (u userApp) form(t *testing.T, b *http.Client, path string, values url.Values, get bool) (int, string) {
	t.Helper()
	if get {
		res, err := b.Get(u.ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
	}
	base, _ := url.Parse(u.ts.URL + "/auth/")
	for _, c := range b.Jar.Cookies(base) {
		if c.Name == "scorix_csrf" {
			values.Set("csrf", c.Value)
		}
	}
	req, _ := http.NewRequest("POST", u.ts.URL+path, strings.NewReader(values.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", u.ts.URL)
	res, err := b.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	body, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(body)
}

func (u userApp) admin(t *testing.T, login string) context.Context {
	t.Helper()
	if _, err := u.web().login.Accounts().Create(context.Background(), identity.User{Login: login}, strongPassword, []string{"admin"}); err != nil {
		t.Fatal(err)
	}
	b := u.browser(t)
	u.signIn(t, b, login, strongPassword)
	return asSession(u.session(t, b))
}

func (u userApp) person(t *testing.T, login string, roles ...string) (identity.User, context.Context) {
	t.Helper()
	usr, err := u.web().login.Accounts().Create(context.Background(), identity.User{Login: login}, strongPassword, roles)
	if err != nil {
		t.Fatal(err)
	}
	b := u.browser(t)
	u.signIn(t, b, login, strongPassword)
	return usr, asSession(u.session(t, b))
}

func (u userApp) bearer(t *testing.T, token string) (context.Context, error) {
	t.Helper()
	h := http.Header{}
	h.Set("Authorization", "Bearer "+token)
	return u.web().chain.Authenticate(kernel.WithVia(context.Background(), kernel.ViaWebSocket), kernel.Call{Header: h})
}

type docPolicy struct{ allowed map[string]bool }

func (p docPolicy) Allow(context.Context, kernel.Principal, string) error { return nil }

func (p docPolicy) AllowOn(_ context.Context, _ kernel.Principal, perm string, r kernel.Resource) error {
	if p.allowed[r.ID] {
		return nil
	}
	return fault.Errorf(fault.CodeDenied, "no %s on %s", perm, r.ID)
}

func (p docPolicy) PlanFor(context.Context, kernel.Principal, string, string) (kernel.Filter, error) {
	return kernel.Filter{Kind: kernel.FilterCheck}, nil
}

func (p docPolicy) AllowMany(_ context.Context, _ kernel.Principal, _ string, rs []kernel.Resource) ([]bool, error) {
	out := make([]bool, len(rs))
	for i, r := range rs {
		out[i] = p.allowed[r.ID]
	}
	return out, nil
}

func TestAMaxAgeRuleOverIPCAsksForStepUp(t *testing.T) {
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	u.Command("app:sudo", func(context.Context, json.RawMessage, ipc.Stream) (any, error) { return nil, nil })
	u.Rule("app:sudo", kernel.Rule{MaxAge: time.Minute})
	_, fresh := u.person(t, "ana")
	if _, err := u.call(fresh, "app:sudo", nil); err != nil {
		t.Fatalf("a fresh sign-in: %v", err)
	}
	stale := kernel.WithAuthInfo(fresh, kernel.AuthInfo{Amr: []string{"pwd"}, AuthTime: time.Now().Add(-time.Hour), Session: "x"})
	_, err := u.call(stale, "app:sudo", nil)
	fe, ok := err.(*fault.Error)
	if !ok || fe.Code != fault.CodeStepUp || fe.Details["max_age"] != int64(60) || fe.Details["login"] != "/auth/confirm" {
		t.Fatalf("a stale sign-in: %#v", err)
	}
}

func TestAnInvitedUserGetsTheInvitedRoles(t *testing.T) {
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	root := u.admin(t, "root")
	inv, err := u.call(root, "sys:auth:users:invite", map[string]any{"login": "dee", "roles": []string{"admin"}})
	if err != nil {
		t.Fatal(err)
	}
	token := strings.TrimPrefix(inv["link"].(string), "/auth/invite#")
	b := u.browser(t)
	if code, _ := u.form(t, b, "/auth/invite", url.Values{"token": {token}, "password": {strongPassword}, "repeat": {strongPassword}}, true); code != 200 {
		t.Fatalf("accept: %d", code)
	}
	dee := asSession(u.session(t, b))
	got, err := u.call(dee, "sys:auth:bindings:list", map[string]any{"subjectKind": "user", "subjectId": u.session(t, b).Principal.ID})
	if err != nil {
		t.Fatalf("the invited admin cannot manage roles: %v", err)
	}
	if bs := got["bindings"].([]any); len(bs) != 1 || bs[0].(map[string]any)["role"] != "admin" {
		t.Fatalf("bindings: %v", got)
	}
	usr, _ := u.web().dir.ByLogin(context.Background(), "dee")
	if _, kept := usr.Attributes["roles"]; kept {
		t.Fatal("the roles were kept as a user attribute instead of role bindings")
	}
}

type denyEngine struct{}

func (denyEngine) Check(context.Context, authz.Request) (authz.Decision, error) {
	return authz.Decision{}, nil
}

func TestPermissiveModeAllowsButAudits(t *testing.T) {
	t.Setenv("SCORIX_AUTHZ_MODE", "permissive")
	t.Setenv("SCORIX_AUTHZ_MODE_UNSAFE", "1")
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	_, ana := u.person(t, "ana")
	if _, err := u.call(ana, "sys:auth:users:list", map[string]any{}); err != nil {
		t.Fatalf("permissive mode refused: %v", err)
	}
	found := false
	for _, a := range *u.audits {
		found = found || (a.Decision == "permissive_deny" && a.Procedure == "sys:auth:users:list")
	}
	if !found {
		t.Fatalf("the let-through was not audited: %+v", *u.audits)
	}
	t.Setenv("SCORIX_AUTHZ_MODE", "lenient")
	t.Setenv("SCORIX_WEB_LOCAL", "")
	a, err := newApp(app.Options{URL: "scorix://app/index.html", Authz: app.Authz{Engine: denyEngine{}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.RunWeb("127.0.0.1:0"); err == nil || !strings.Contains(err.Error(), "SCORIX_AUTHZ_MODE") {
		t.Fatalf("a bad mode: %v", err)
	}
}

func TestAReplayedTOTPCodeIsRefused(t *testing.T) {
	masterKey(t)
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	_, ana := u.person(t, "ana")
	en, err := u.call(ana, "sys:auth:me:mfa:enroll", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	secret, err := totp.Decode(en["secret"].(string))
	if err != nil {
		t.Fatal(err)
	}
	conf, err := u.call(ana, "sys:auth:me:mfa:confirm", map[string]any{"code": totp.Code(secret, time.Now())})
	if err != nil || len(conf["codes"].([]any)) != identity.RecoveryCodeCount {
		t.Fatalf("confirm: %v %v", conf, err)
	}
	code := totp.Code(secret, time.Now().Add(30*time.Second))
	first := u.browser(t)
	u.signIn(t, first, "ana", strongPassword)
	if status, _ := u.form(t, first, "/auth/mfa", url.Values{"code": {code}}, false); status != 200 {
		t.Fatalf("the first use of a code: %d", status)
	}
	again := u.browser(t)
	u.signIn(t, again, "ana", strongPassword)
	if status, _ := u.form(t, again, "/auth/mfa", url.Values{"code": {code}}, false); status != http.StatusUnauthorized {
		t.Fatalf("a replayed code: %d", status)
	}
}

func TestAnMFAEnrolmentStartedOnOneReplicaFinishesOnAnother(t *testing.T) {
	masterKey(t)
	dsn := filepath.Join(t.TempDir(), "app.db")
	one, two := bootUsers(t, dsn), bootUsers(t, dsn)
	_, ana := one.person(t, "ana")
	en, err := one.call(ana, "sys:auth:me:mfa:enroll", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	secret, err := totp.Decode(en["secret"].(string))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := two.call(ana, "sys:auth:me:mfa:confirm", map[string]any{"code": "000000"}); err == nil {
		t.Fatal("a wrong code confirmed the enrolment")
	}
	conf, err := two.call(ana, "sys:auth:me:mfa:confirm", map[string]any{"code": totp.Code(secret, time.Now())})
	if err != nil || len(conf["codes"].([]any)) != identity.RecoveryCodeCount {
		t.Fatalf("confirming on the other replica: %v %v", conf, err)
	}
	if _, err := one.call(ana, "sys:auth:me:mfa:confirm", map[string]any{"code": totp.Code(secret, time.Now())}); fault.CodeOf(err) != fault.CodeInvalid {
		t.Fatalf("a confirmed enrolment was confirmed again on the first replica: %v", err)
	}
}

func TestTheCLICanDisableMFA(t *testing.T) {
	masterKey(t)
	dsn := filepath.Join(t.TempDir(), "app.db")
	u := bootUsers(t, dsn)
	usr, _ := u.person(t, "ana")
	st := u.web().stores
	if err := st.MFA.PutFactor(context.Background(), identity.Factor{UserID: usr.ID, Kind: identity.FactorTOTP, Secret: []byte("12345678901234567890")}); err != nil {
		t.Fatal(err)
	}
	u.ts.Close()
	u.stopModules()
	cli := func() (int, string) {
		a, err := newApp(app.Options{URL: "scorix://app/index.html"})
		if err != nil {
			t.Fatal(err)
		}
		a.SetModuleConfig("sqlx", map[string]any{"dsn": dsn})
		useSQL(a)
		var out strings.Builder
		code := a.runCLI([]string{"admin", "disable-mfa", "ana"}, cliIO{in: strings.NewReader(""), out: &out, err: &out})
		return code, out.String()
	}
	if code, out := cli(); code != app.ExitOK {
		t.Fatalf("disable-mfa: %d %s", code, out)
	}
	if code, out := cli(); code != app.ExitNotFound {
		t.Fatalf("disable-mfa with nothing to disable: %d %s", code, out)
	}
}

func TestATokenLosesWhatItsOwnerLoses(t *testing.T) {
	roles := []authz.Role{
		{Name: "viewer", Permissions: []string{"app.read", app.PermTokensOwn}},
		{Name: "admin", Permissions: []string{app.PermUsersManage, app.PermRolesGrant}},
	}
	u := bootWith(t, filepath.Join(t.TempDir(), "app.db"), app.Options{Authz: app.Authz{Roles: roles, Superuser: "admin"}}, func(a *appAuth) {
		a.Command("app:read", func(context.Context, json.RawMessage, ipc.Stream) (any, error) { return nil, nil })
		a.Rule("app:read", kernel.Rule{Permission: "app.read", Effect: kernel.EffectReadonly})
	})
	root := u.admin(t, "root")
	ana, asAna := u.person(t, "ana", "viewer")
	made, err := u.call(asAna, "sys:auth:tokens:create", map[string]any{"name": "ci"})
	if err != nil || !strings.HasPrefix(made["token"].(string), defaultTokenPrefix+"_") {
		t.Fatalf("create: %v %v", made, err)
	}
	listed, err := u.call(asAna, "sys:auth:tokens:list", map[string]any{})
	if err != nil || strings.Contains(mustJSON(listed), made["token"].(string)) || len(listed["tokens"].([]any)) != 1 {
		t.Fatalf("list: %v %v", listed, err)
	}
	ctx, err := u.bearer(t, made["token"].(string))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := u.call(ctx, "app:read", nil); err != nil {
		t.Fatalf("the token cannot do what its owner can: %v", err)
	}
	if _, err := u.call(root, "sys:auth:bindings:revoke", map[string]any{"subjectKind": "user", "subjectId": ana.ID, "role": "viewer"}); err != nil {
		t.Fatal(err)
	}
	ctx, err = u.bearer(t, made["token"].(string))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := u.call(ctx, "app:read", nil); fault.CodeOf(err) != fault.CodeDenied {
		t.Fatalf("the token kept a permission its owner lost: %v", err)
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestATokenSurvivesItsOwnersPasswordChangeButNotDisabling(t *testing.T) {
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	u.admin(t, "root")
	ana, asAna := u.person(t, "ana", "admin")
	made, err := u.call(asAna, "sys:auth:tokens:create", map[string]any{"name": "ci"})
	if err != nil {
		t.Fatal(err)
	}
	token := made["token"].(string)
	acc := u.web().login.Accounts()
	if _, err := acc.SetPassword(context.Background(), ana, "a brand new passphrase", false, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := u.bearer(t, token); err != nil {
		t.Fatalf("a password change ended the token: %v", err)
	}
	if _, err := acc.Update(context.Background(), ana.ID, web.UserChange{Disabled: new(true)}); err != nil {
		t.Fatal(err)
	}
	if _, err := u.bearer(t, token); fault.CodeOf(err) != fault.CodeUnauthenticated {
		t.Fatalf("a disabled owner's token still works: %v", err)
	}
}

func TestEverySecurityEventReachesTheWebhook(t *testing.T) {
	var mu sync.Mutex
	got := map[string]int{}
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Type string `json:"type"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if r.Header.Get("webhook-signature") != "" {
			mu.Lock()
			got[body.Type]++
			mu.Unlock()
		}
	}))
	defer hook.Close()
	var key [32]byte
	_, _ = rand.Read(key[:])
	sink, err := events.WebhookEvents(hook.URL, "whsec_"+base64.StdEncoding.EncodeToString(key[:]))
	if err != nil {
		t.Fatal(err)
	}
	u := bootWithAuth(t, filepath.Join(t.TempDir(), "app.db"), app.Options{}, Options{Hooks: &identity.Hooks{Events: sink}}, nil)
	root := u.admin(t, "root")
	made, err := u.call(root, "sys:auth:users:create", map[string]any{"login": "ana", "password": strongPassword})
	if err != nil {
		t.Fatal(err)
	}
	id := made["id"].(string)
	steps := []struct {
		name string
		req  map[string]any
	}{
		{"sys:auth:users:update", map[string]any{"id": id, "name": "Ana"}},
		{"sys:auth:users:resetPassword", map[string]any{"id": id, "password": "another fine passphrase"}},
	}
	for _, s := range steps {
		if _, err := u.call(root, s.name, s.req); err != nil {
			t.Fatalf("%s: %v", s.name, err)
		}
	}
	_, bo := u.person(t, "bo")
	if _, err := u.call(bo, "sys:auth:users:list", map[string]any{}); fault.CodeOf(err) != fault.CodeDenied {
		t.Fatalf("bo listed users: %v", err)
	}
	if _, err := u.call(bo, "sys:auth:logout", nil); err != nil {
		t.Fatal(err)
	}
	u.failUntilThrottledForMinutes(t, "ghost")
	if code := u.signIn(t, u.browser(t), "ghost", "wrong wrong wrong"); code != http.StatusTooManyRequests {
		t.Fatalf("a throttled sign-in: %d", code)
	}
	if _, err := u.call(root, "sys:auth:users:disable", map[string]any{"id": id}); err != nil {
		t.Fatal(err)
	}
	if _, err := u.call(root, "sys:auth:users:disable", map[string]any{"id": id, "disabled": false}); err != nil {
		t.Fatal(err)
	}
	if _, err := u.call(root, "sys:auth:users:delete", map[string]any{"id": id}); err != nil {
		t.Fatal(err)
	}
	want := []string{identity.EventUserCreated, identity.EventUserUpdated, identity.EventUserDisabled, identity.EventUserEnabled, identity.EventUserDeleted,
		identity.EventCredentialChanged, identity.EventSignInSucceeded, identity.EventSignInFailed, identity.EventSignInThrottled,
		identity.EventAccessDenied, identity.EventSessionRevoked}
	deadline := time.Now().Add(10 * time.Second)
	for {
		mu.Lock()
		var missing []string
		for _, w := range want {
			if got[w] == 0 {
				missing = append(missing, w)
			}
		}
		mu.Unlock()
		if len(missing) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("never reached the webhook: %v", missing)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestDeletingAUserLeavesNothingBehind(t *testing.T) {
	var mu sync.Mutex
	var events []identity.Event
	u := bootWithAuth(t, filepath.Join(t.TempDir(), "app.db"), app.Options{}, Options{Hooks: &identity.Hooks{Events: func(_ context.Context, e identity.Event) {
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
	}}}, nil)
	root := u.admin(t, "root")
	ana, asAna := u.person(t, "ana", "admin")
	team, err := u.call(root, "sys:auth:teams:create", map[string]any{"name": "ops"})
	if err != nil {
		t.Fatal(err)
	}
	calls := []struct {
		name string
		req  map[string]any
		ctx  context.Context
	}{
		{"sys:auth:teams:addMember", map[string]any{"teamId": team["id"], "userId": ana.ID}, root},
		{"sys:auth:grants:grant", map[string]any{"subjectKind": "user", "subjectId": ana.ID, "role": "admin", "resourceType": "doc", "resourceId": "1"}, root},
		{"sys:auth:tokens:create", map[string]any{"name": "ci"}, asAna},
	}
	for _, c := range calls {
		if _, err := u.call(c.ctx, c.name, c.req); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
	}
	ctx := context.Background()
	st := u.web().stores
	if err := st.MFA.PutFactor(ctx, identity.Factor{UserID: ana.ID, Kind: identity.FactorTOTP, Secret: []byte("12345678901234567890")}); err != nil {
		t.Fatal(err)
	}
	if _, err := u.call(root, "sys:auth:users:delete", map[string]any{"id": ana.ID}); err != nil {
		t.Fatal(err)
	}
	bs, _ := st.Bindings.Bindings(ctx, identity.SubjectUser, ana.ID)
	teams, _ := st.Teams.TeamsOf(ctx, ana.ID)
	tokens, _ := st.Tokens.Tokens(ctx, ana.ID)
	factors, _ := st.MFA.Factors(ctx, ana.ID)
	grants, _, _ := u.web().grants.Tuples(ctx, authz.TupleQuery{Subject: authz.Entity{Type: "user", ID: ana.ID}})
	if len(bs)+len(teams)+len(tokens)+len(factors)+len(grants) != 0 {
		t.Fatalf("left behind: %v %v %v %v %v", bs, teams, tokens, factors, grants)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		deleted := slices.ContainsFunc(events, func(e identity.Event) bool { return e.Type == identity.EventUserDeleted && e.User == ana.ID })
		mu.Unlock()
		if deleted {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("no user.deleted event")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestTheAuditListPagesOnTheServer(t *testing.T) {
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	root := u.admin(t, "root")
	for _, name := range []string{"a", "b", "c", "d", "e"} {
		if _, err := u.call(root, "sys:auth:teams:create", map[string]any{"name": name}); err != nil {
			t.Fatal(err)
		}
	}
	var seen []string
	cursor := ""
	for pages := 0; pages < 10; pages++ {
		page, err := u.call(root, "sys:auth:audit:list", map[string]any{"procedure": "sys:auth:teams:create", "limit": 2, "cursor": cursor})
		if err != nil {
			t.Fatal(err)
		}
		entries := page["entries"].([]any)
		if len(entries) > 2 {
			t.Fatalf("a page of %d over a limit of 2", len(entries))
		}
		for _, e := range entries {
			if e := e.(map[string]any); e["decision"] != "superuser" {
				seen = append(seen, e["id"].(string))
			}
		}
		if cursor = page["nextCursor"].(string); cursor == "" {
			break
		}
	}
	if len(seen) != 5 || len(slices.Compact(slices.Sorted(slices.Values(seen)))) != 5 {
		t.Fatalf("paged %v", seen)
	}
	export, err := u.call(root, "sys:auth:audit:export", map[string]any{"procedure": "sys:auth:teams:create"})
	if err != nil || strings.Count(export["jsonl"].(string), `"decision":"allow"`) != 5 {
		t.Fatalf("export: %v %v", export, err)
	}
}
