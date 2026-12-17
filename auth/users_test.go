package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/tradalab/scorix/app"
	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/totp"
	"github.com/tradalab/scorix/auth/internal/web"
	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
)

const strongPassword = "correct horse battery staple"

type userApp struct {
	*appAuth
	ts     *httptest.Server
	audits *[]kernel.Audit
}

func bootUsers(t *testing.T, dsn string) userApp {
	t.Helper()
	t.Setenv("SCORIX_WEB_LOCAL", "1")
	t.Setenv("SCORIX_WEB_SESSIONS", "")
	audits := &[]kernel.Audit{}
	a, err := newApp(app.Options{URL: "scorix://app/index.html", Audit: func(_ context.Context, r kernel.Audit) { *audits = append(*audits, r) }})
	if err != nil {
		t.Fatal(err)
	}
	a.Serve("scorix", fstest.MapFS{"index.html": {Data: []byte("<html></html>")}})
	a.SetModuleConfig("sqlx", map[string]any{"dsn": dsn})
	useSQL(a)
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

func (u userApp) browser(t *testing.T) *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar, Timeout: 10 * time.Second}
}

func (u userApp) signIn(t *testing.T, b *http.Client, login, pw string) int {
	t.Helper()
	res, err := b.Get(u.ts.URL + "/auth/login")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	base, _ := url.Parse(u.ts.URL + "/auth/")
	csrf := ""
	for _, c := range b.Jar.Cookies(base) {
		if c.Name == "scorix_csrf" {
			csrf = c.Value
		}
	}
	req, _ := http.NewRequest("POST", u.ts.URL+"/auth/login", strings.NewReader(url.Values{"username": {login}, "password": {pw}, "csrf": {csrf}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", u.ts.URL)
	res, err = b.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	return res.StatusCode
}

func (u userApp) failUntilThrottledForMinutes(t *testing.T, login string) {
	t.Helper()
	for range 5 {
		if code := u.signIn(t, u.browser(t), login, "wrong wrong wrong"); code != http.StatusUnauthorized {
			t.Fatalf("a free failed sign-in of %s: %d", login, code)
		}
	}
	now := time.Now()
	for range 5 {
		if err := u.web().dir.Fail(context.Background(), identity.AccountKey(login), now); err != nil {
			t.Fatal(err)
		}
	}
}

func (u userApp) session(t *testing.T, b *http.Client) identity.Session {
	t.Helper()
	base, _ := url.Parse(u.ts.URL)
	for _, c := range b.Jar.Cookies(base) {
		if c.Name == web.NewCookies("scorix").Session(false) {
			s, err := u.web().sessions.Get(context.Background(), c.Value)
			if err != nil {
				t.Fatal(err)
			}
			return s
		}
	}
	t.Fatal("no session cookie")
	return identity.Session{}
}

func asSession(s identity.Session) context.Context {
	ctx := caller(context.Background(), kernel.ViaWebSocket, s.Principal)
	return kernel.WithAuthInfo(ctx, s.Info)
}

func (u userApp) call(ctx context.Context, name string, req any) (map[string]any, error) {
	body, _ := json.Marshal(req)
	raw, err := u.invoke(ctx, name, body)
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	_ = json.Unmarshal(raw, &out)
	return out, nil
}

func TestALocalUserSignsInAgainstTheAppsOwnDatabase(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "app.db")
	u := bootUsers(t, dsn)
	if _, err := u.web().login.Accounts().Create(context.Background(), identity.User{Login: "root"}, strongPassword, []string{app.DefaultAdminRole().Name}); err != nil {
		t.Fatal(err)
	}
	b := u.browser(t)
	if code := u.signIn(t, b, "root", strongPassword); code != 200 {
		t.Fatalf("sign-in: %d", code)
	}
	res, err := b.Get(u.ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("the app after sign-in: %d", res.StatusCode)
	}
	if code := u.signIn(t, u.browser(t), "root", "wrong wrong wrong"); code != http.StatusUnauthorized {
		t.Fatalf("a wrong password: %d", code)
	}
}

func TestUserCommandsNeedAnAdminAndPageOnTheServer(t *testing.T) {
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	acc := u.web().login.Accounts()
	bg := context.Background()
	if _, err := acc.Create(bg, identity.User{Login: "root"}, strongPassword, []string{app.DefaultAdminRole().Name}); err != nil {
		t.Fatal(err)
	}
	for _, login := range []string{"ana", "bo", "cy"} {
		if _, err := acc.Create(bg, identity.User{Login: login}, strongPassword, nil); err != nil {
			t.Fatal(err)
		}
	}
	root, ana := u.browser(t), u.browser(t)
	u.signIn(t, root, "root", strongPassword)
	u.signIn(t, ana, "ana", strongPassword)
	asRoot, asAna := asSession(u.session(t, root)), asSession(u.session(t, ana))

	if _, err := u.call(asAna, "sys:auth:users:list", map[string]any{}); fault.CodeOf(err) != fault.CodeDenied {
		t.Fatalf("a non-admin listed users: %v", err)
	}
	var logins []string
	cursor := ""
	for pages := 0; pages < 5; pages++ {
		page, err := u.call(asRoot, "sys:auth:users:list", map[string]any{"limit": 3, "cursor": cursor})
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range page["users"].([]any) {
			logins = append(logins, x.(map[string]any)["login"].(string))
		}
		if cursor = page["nextCursor"].(string); cursor == "" {
			break
		}
	}
	if strings.Join(logins, ",") != "ana,bo,cy,root" {
		t.Fatalf("paged %v", logins)
	}

	inv, err := u.call(asRoot, "sys:auth:users:invite", map[string]any{"login": "dee", "roles": []string{app.DefaultAdminRole().Name}})
	if err != nil || !strings.HasPrefix(inv["link"].(string), "/auth/invite#") {
		t.Fatalf("%v %v", inv, err)
	}

	reset, err := u.call(asRoot, "sys:auth:users:resetPassword", map[string]any{"id": u.session(t, ana).Principal.ID})
	if err != nil || reset["password"] == "" {
		t.Fatalf("%v %v", reset, err)
	}
	res, err := ana.Get(u.ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode == http.StatusOK {
		t.Fatal("ana's session outlived the reset of her password")
	}
	got, _ := u.web().dir.ByLogin(bg, "ana")
	if !got.MustChange {
		t.Fatal("a reset password need not be changed")
	}

	if _, err := u.call(asRoot, "sys:auth:users:link", map[string]any{"id": got.ID, "source": "oidc:https://id.example", "subject": "ana-sub"}); err != nil {
		t.Fatal(err)
	}
	if linked, err := u.web().dir.BySource(bg, "oidc:https://id.example", "ana-sub"); err != nil || linked.ID != got.ID {
		t.Fatalf("%+v %v", linked, err)
	}

	var audited []string
	for _, a := range *u.audits {
		audited = append(audited, a.Procedure)
	}
	for _, want := range []string{"sys:auth:users:invite", "sys:auth:users:resetPassword", "sys:auth:users:link"} {
		if !strings.Contains(strings.Join(audited, " "), want) {
			t.Errorf("%s was not audited: %v", want, audited)
		}
	}
	for _, name := range []string{"sys:auth:users:invite", "sys:auth:users:delete"} {
		if r := u.ruleOf(name); r.MaxAge != DefaultLifetimes.AdminMaxAge || !r.Audit {
			t.Errorf("%s: %+v", name, r)
		}
	}
	if r := u.ruleOf("sys:auth:me:password"); r.MaxAge != DefaultLifetimes.OwnMaxAge {
		t.Errorf("sys:auth:me:password: %+v", r)
	}
}

func TestMyPasswordChangeKeepsThisSessionAndEndsTheOthers(t *testing.T) {
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	if _, err := u.web().login.Accounts().Create(context.Background(), identity.User{Login: "ana"}, strongPassword, nil); err != nil {
		t.Fatal(err)
	}
	here, there := u.browser(t), u.browser(t)
	u.signIn(t, here, "ana", strongPassword)
	u.signIn(t, there, "ana", strongPassword)
	mine := u.session(t, here)
	if _, err := u.call(asSession(mine), "sys:auth:me:password", map[string]any{"current": strongPassword, "password": "a brand new passphrase"}); err != nil {
		t.Fatal(err)
	}
	for b, want := range map[*http.Client]int{here: 200, there: http.StatusUnauthorized} {
		res, err := b.Get(u.ts.URL + "/")
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != want {
			t.Errorf("%d, want %d", res.StatusCode, want)
		}
	}
}

func TestTheCLICanRecoverTheLastAdmin(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "app.db")
	cli := func(stdin string, args ...string) (int, string, []kernel.Audit) {
		t.Helper()
		var audits []kernel.Audit
		a, err := newApp(app.Options{URL: "scorix://app/index.html", Audit: func(_ context.Context, r kernel.Audit) { audits = append(audits, r) }})
		if err != nil {
			t.Fatal(err)
		}
		a.SetModuleConfig("sqlx", map[string]any{"dsn": dsn})
		useSQL(a)
		var out, errb bytes.Buffer
		code := a.runCLI(args, cliIO{in: strings.NewReader(stdin), out: &out, err: &errb})
		return code, out.String() + errb.String(), audits
	}
	if code, out, audits := cli(strongPassword+"\n", "admin", "create", "root"); code != app.ExitOK || len(audits) != 1 || audits[0].Procedure != "admin:create" || audits[0].Transport != "cli" || audits[0].Principal != app.LocalPrincipal() {
		t.Fatalf("create: %d %s %+v", code, out, audits)
	}
	if code, out, _ := cli("", "admin", "list"); code != app.ExitOK || !strings.Contains(out, "root") || !strings.Contains(out, "admin") {
		t.Fatalf("list: %d %s", code, out)
	}
	if code, out, _ := cli("films+pic+galeries\n", "admin", "reset-password", "root"); code == app.ExitOK || !strings.Contains(out, "common") {
		t.Fatalf("a common password: %d %s", code, out)
	}
	if code, out, _ := cli("a brand new passphrase\n", "admin", "reset-password", "root"); code != app.ExitOK {
		t.Fatalf("reset: %d %s", code, out)
	}
	if code, out, _ := cli("", "admin", "disable-mfa", "root"); code == app.ExitOK {
		t.Fatalf("disable-mfa without second factors in the database: %d %s", code, out)
	}

	running := bootUsers(t, dsn)
	if code := running.signIn(t, running.browser(t), "root", "a brand new passphrase"); code != 200 {
		t.Fatalf("the recovered admin cannot sign in: %d", code)
	}
	if code, out, _ := cli(strongPassword+"\n", "admin", "reset-password", "root"); code != app.ExitUnavailable || !strings.Contains(out, "the app is running") {
		t.Fatalf("the CLI wrote under a running app: %d %s", code, out)
	}
}

func TestTheCLICreatesTheFirstAdminWithTheAppsSuperuserRole(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "app.db")
	setup := func(a *appAuth) error {
		a.SetModuleConfig("sqlx", map[string]any{"dsn": dsn})
		useSQL(a)
		return nil
	}
	o := app.Options{URL: "scorix://app/index.html", Authz: app.Authz{Superuser: "owner", Roles: []authz.Role{
		{Name: "viewer", Permissions: []string{"console.read"}},
		{Name: "owner", Permissions: []string{app.PermUsersManage, app.PermRolesGrant}},
	}}}
	var out, errb bytes.Buffer
	if code := runCLIWith(o, []string{"admin", "create", "root"}, setup, cliIO{in: strings.NewReader(strongPassword + "\n"), out: &out, err: &errb}); code != app.ExitOK {
		t.Fatalf("create: %d %s %s", code, out.String(), errb.String())
	}
	out.Reset()
	if code := runCLIWith(o, []string{"admin", "list"}, setup, cliIO{in: strings.NewReader(""), out: &out, err: &errb}); code != app.ExitOK || !strings.Contains(out.String(), "owner") || strings.Contains(out.String(), app.DefaultAdminRole().Name) {
		t.Fatalf("the first admin does not hold the app's superuser role: %d %s %s", code, out.String(), errb.String())
	}
}

func TestAForwardedClientAddressNeverSignsACallerIn(t *testing.T) {
	t.Setenv("SCORIX_CLIENT_IP_PROXIES", "127.0.0.0/8")
	t.Setenv("SCORIX_WEB_PEERS", "203.0.113.6=ana")
	a, err := newApp(app.Options{URL: "scorix://app/index.html"})
	if err != nil {
		t.Fatal(err)
	}
	a.Serve("scorix", fstest.MapFS{"index.html": {Data: []byte("<html></html>")}})
	ts := httptest.NewServer(a.Handler())
	defer ts.Close()
	req, _ := http.NewRequest("GET", ts.URL+"/", nil)
	req.Header.Set("X-Forwarded-For", "203.0.113.6")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("a forwarded address passed as the peer it names: %d", res.StatusCode)
	}
	req.RemoteAddr = "127.0.0.1:5000"
	if got := a.web().clientIP.Of(req); got != "203.0.113.6" {
		t.Fatalf("the proxied client address is %q", got)
	}
}

func TestAnAdminSeesAndEndsAnotherUsersWebSessions(t *testing.T) {
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	acc := u.web().login.Accounts()
	bg := context.Background()
	if _, err := acc.Create(bg, identity.User{Login: "root"}, strongPassword, []string{app.DefaultAdminRole().Name}); err != nil {
		t.Fatal(err)
	}
	ana, err := acc.Create(bg, identity.User{Login: "ana"}, strongPassword, nil)
	if err != nil {
		t.Fatal(err)
	}
	root, laptop, phone := u.browser(t), u.browser(t), u.browser(t)
	u.signIn(t, root, "root", strongPassword)
	u.signIn(t, laptop, "ana", strongPassword)
	u.signIn(t, phone, "ana", strongPassword)
	asRoot, asAna := asSession(u.session(t, root)), asSession(u.session(t, laptop))
	signedIn := func(b *http.Client) bool {
		res, err := b.Get(u.ts.URL + "/")
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		return res.StatusCode == http.StatusOK
	}

	if _, err := u.call(asAna, "sys:auth:users:sessions", map[string]any{"userId": ana.ID}); fault.CodeOf(err) != fault.CodeDenied {
		t.Fatalf("a non-admin listed sessions of a user: %v", err)
	}
	list, err := u.call(asRoot, "sys:auth:users:sessions", map[string]any{"userId": ana.ID})
	if err != nil {
		t.Fatal(err)
	}
	sessions := list["sessions"].([]any)
	if len(sessions) != 2 {
		t.Fatalf("ana has two sessions, listed %v", sessions)
	}
	first := sessions[0].(map[string]any)
	if first["ip"] == "" || first["userAgent"] == "" || first["current"] != false || first["created"] == nil {
		t.Fatalf("a listed session lacks what tells it apart: %v", first)
	}
	if mine, _ := u.call(asRoot, "sys:auth:users:sessions", map[string]any{"userId": u.session(t, root).Principal.ID}); mine["sessions"].([]any)[0].(map[string]any)["current"] != true {
		t.Fatalf("the admin's own session is not marked current: %v", mine)
	}

	laptopHandle := u.session(t, laptop).Handle()
	got, err := u.call(asRoot, "sys:auth:users:revokeSessions", map[string]any{"userId": ana.ID, "handle": laptopHandle})
	if err != nil || got["ended"] != float64(1) {
		t.Fatalf("%v %v", got, err)
	}
	if signedIn(laptop) || !signedIn(phone) {
		t.Fatal("ending one session by its handle did not end exactly that one")
	}
	if _, err := u.call(asRoot, "sys:auth:users:revokeSessions", map[string]any{"userId": ana.ID, "handle": laptopHandle}); fault.CodeOf(err) != fault.CodeNotFound {
		t.Fatalf("an ended handle: %v", err)
	}
	got, err = u.call(asRoot, "sys:auth:users:revokeSessions", map[string]any{"userId": ana.ID})
	if err != nil || got["ended"] != float64(1) || signedIn(phone) {
		t.Fatalf("an empty handle did not end every session left: %v %v", got, err)
	}
	if !signedIn(root) {
		t.Fatal("ending ana's sessions ended the admin's")
	}

	audited := false
	for _, a := range *u.audits {
		audited = audited || a.Procedure == "sys:auth:users:revokeSessions"
	}
	if !audited {
		t.Error("sys:auth:users:revokeSessions was not audited")
	}
	if r := u.ruleOf("sys:auth:users:revokeSessions"); r.MaxAge != DefaultLifetimes.AdminMaxAge || !r.Audit || r.Permission != app.PermSessionsRevoke || r.Agent != kernel.AgentDeny {
		t.Errorf("sys:auth:users:revokeSessions: %+v", r)
	}
	if r := u.ruleOf("sys:auth:users:sessions"); r.Permission != app.PermSessionsRevoke || r.Effect != kernel.EffectReadonly {
		t.Errorf("sys:auth:users:sessions: %+v", r)
	}
}

func TestSessionsOfAnUnknownOrUnnamedUserAreRefused(t *testing.T) {
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	if _, err := u.web().login.Accounts().Create(context.Background(), identity.User{Login: "root"}, strongPassword, []string{app.DefaultAdminRole().Name}); err != nil {
		t.Fatal(err)
	}
	b := u.browser(t)
	u.signIn(t, b, "root", strongPassword)
	asRoot := asSession(u.session(t, b))
	if _, err := u.call(asRoot, "sys:auth:users:sessions", map[string]any{"userId": "nobody"}); fault.CodeOf(err) != fault.CodeNotFound {
		t.Fatalf("an unknown user: %v", err)
	}
	if _, err := u.call(asRoot, "sys:auth:users:revokeSessions", map[string]any{}); fault.CodeOf(err) != fault.CodeInvalid {
		t.Fatalf("no user named: %v", err)
	}
}

type countedFactors struct {
	identity.MFAStore
	batched, single *int
}

func (c countedFactors) WithTOTP(ctx context.Context, ids []string) (map[string]bool, error) {
	*c.batched++
	return c.MFAStore.WithTOTP(ctx, ids)
}

func (c countedFactors) Factors(ctx context.Context, id string) ([]identity.Factor, error) {
	*c.single++
	return c.MFAStore.Factors(ctx, id)
}

type countedPasskeys struct {
	identity.PasskeyStore
	batched, single *int
}

func (c countedPasskeys) Count(ctx context.Context, ids []string) (map[string]int, error) {
	*c.batched++
	return c.PasskeyStore.Count(ctx, ids)
}

func (c countedPasskeys) List(ctx context.Context, id string) ([]identity.Passkey, error) {
	*c.single++
	return c.PasskeyStore.List(ctx, id)
}

func TestTheUserListShowsWhoHasTwoStepSignIn(t *testing.T) {
	masterKey(t)
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	root := u.admin(t, "root")
	ana, asAna := u.person(t, "ana")
	bo, _ := u.person(t, "bo")
	u.person(t, "cy")
	en, err := u.call(asAna, "sys:auth:me:mfa:enroll", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	secret, _ := totp.Decode(en["secret"].(string))
	if _, err := u.call(asAna, "sys:auth:me:mfa:confirm", map[string]any{"code": totp.Code(secret, time.Now())}); err != nil {
		t.Fatal(err)
	}
	w := u.web()
	for i, owner := range []string{ana.ID, bo.ID, bo.ID} {
		p := identity.Passkey{UserID: owner, CredentialID: []byte{byte(i + 1)}, PublicKey: []byte{1}, Created: time.Now()}
		if err := w.stores.Passkeys.Put(context.Background(), p); err != nil {
			t.Fatal(err)
		}
	}
	var batched, single int
	st := w.stores
	st.MFA = countedFactors{MFAStore: st.MFA, batched: &batched, single: &single}
	st.Passkeys = countedPasskeys{PasskeyStore: st.Passkeys, batched: &batched, single: &single}
	w.login.AttachStores(st, w.grants)

	page, err := u.call(root, "sys:auth:users:list", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, x := range page["users"].([]any) {
		m := x.(map[string]any)
		passkeys, _ := m["passkeys"].(float64)
		got[m["login"].(string)] = fmt.Sprintf("mfa=%v passkeys=%v", m["mfa"] == true, passkeys)
	}
	want := map[string]string{"root": "mfa=false passkeys=0", "ana": "mfa=true passkeys=1", "bo": "mfa=false passkeys=2", "cy": "mfa=false passkeys=0"}
	for login, w := range want {
		if got[login] != w {
			t.Errorf("%s: %s, want %s", login, got[login], w)
		}
	}
	if batched != 2 || single != 0 {
		t.Fatalf("listing 4 users read second factors %d times in batch and %d times one by one, want 2 and 0", batched, single)
	}
	one, err := u.call(root, "sys:auth:users:get", map[string]any{"login": "bo"})
	if err != nil || one["passkeys"] != float64(2) || one["mfa"] == true {
		t.Fatalf("users:get of bo = %v %v", one, err)
	}
}
