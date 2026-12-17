package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/gorilla/websocket"

	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/internal/ipc"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/webview"
)

type fakeAuth struct {
	people   bool
	nobody   bool
	forge    bool
	parts    AuthzParts
	attached AuthHost
	mu       sync.Mutex
	end      func()
	stepUps  int
	denied   []string
	audited  []string
	closed   bool
}

var _ Auth = (*fakeAuth)(nil)

var someone = kernel.Principal{Kind: kernel.User, ID: "someone"}

func (f *fakeAuth) SeamVersion() int { return AuthSeamVersion }

func (f *fakeAuth) Attach(_ *App, h AuthHost) error {
	f.attached = h
	return nil
}

func (f *fakeAuth) Prepare() (bool, bool, error) { return true, f.people, nil }

func (f *fakeAuth) Open(context.Context, bool) (AuthzParts, error) { return f.parts, nil }

func (f *fakeAuth) Caller(r *http.Request) (context.Context, bool, error) {
	if f.nobody {
		return r.Context(), false, nil
	}
	if f.forge {
		return caller(r.Context(), kernel.ViaIPC, LocalPrincipal()), false, nil
	}
	return kernel.WithPrincipal(r.Context(), someone), false, nil
}

func (f *fakeAuth) Mount(*http.ServeMux) {}

func (f *fakeAuth) Refuse(http.ResponseWriter, *http.Request, error) bool { return false }

func (f *fakeAuth) StartSession(http.ResponseWriter, *http.Request, context.Context) error {
	return nil
}

func (f *fakeAuth) Watch(_ *http.Request, _ <-chan struct{}, end func()) func() bool {
	f.mu.Lock()
	f.end = end
	f.mu.Unlock()
	return func() bool { return true }
}

func (f *fakeAuth) StepUp(_ context.Context, fe *fault.Error) *fault.Error {
	f.mu.Lock()
	f.stepUps++
	f.mu.Unlock()
	return fe.With("login", "/elsewhere/login")
}

func (f *fakeAuth) Audit(_ context.Context, rec kernel.Audit) bool {
	f.mu.Lock()
	f.audited = append(f.audited, rec.Procedure)
	f.mu.Unlock()
	return true
}

func (f *fakeAuth) Denied(_ context.Context, _ kernel.Principal, procedure, permission string, _ kernel.Resource) {
	f.mu.Lock()
	f.denied = append(f.denied, procedure+" "+permission)
	f.mu.Unlock()
}

func (f *fakeAuth) Serve(context.Context, string) error { return nil }

func (f *fakeAuth) Admin(context.Context, []string, AdminIO) int { return ExitOK }

func (f *fakeAuth) Close() { f.closed = true }

func fakeApp(t *testing.T, f *fakeAuth, opts Options) (*App, *httptest.Server) {
	t.Helper()
	opts.URL, opts.Auth = "scorix://app/index.html", f
	a, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	a.Serve("scorix", fstest.MapFS{"index.html": {Data: []byte("<html></html>")}})
	a.Command("doc:edit", func(context.Context, json.RawMessage, ipc.Stream) (any, error) { return nil, nil })
	a.Rule("doc:edit", kernel.Rule{Permission: "doc.edit", Audit: true})
	ts := httptest.NewServer(a.Handler())
	t.Cleanup(func() {
		ts.Close()
		a.stopModules()
	})
	return a, ts
}

func TestAnAuthWithManyPeopleAndNothingDecidingPermissionsStopsWebMode(t *testing.T) {
	t.Setenv("SCORIX_AUTHZ_MODE", "")
	a, ts := fakeApp(t, &fakeAuth{people: true}, Options{})
	if err := a.authFailure(); !errors.Is(err, errNoPolicy) {
		t.Fatalf("web mode started open: %v", err)
	}
	res, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusInternalServerError {
		t.Fatalf("a page loaded while web mode refused to start: %d", res.StatusCode)
	}
}

func TestAnAuthThatForgetsThePrincipalIsRefused(t *testing.T) {
	_, ts := fakeApp(t, &fakeAuth{nobody: true}, Options{})
	for _, path := range []string{"/", "/ipc"} {
		res, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != http.StatusInternalServerError {
			t.Fatalf("%s: %d, want 500 for an Auth that named no one", path, res.StatusCode)
		}
	}
}

func TestAPolicyAllowAllOrOnePersonLetsAnAuthStart(t *testing.T) {
	t.Setenv("SCORIX_AUTHZ_MODE", "")
	everyone := kernel.PolicyFunc(func(context.Context, kernel.Principal, string) error { return nil })
	for name, c := range map[string]struct {
		people bool
		opts   Options
	}{
		"a policy":   {true, Options{Policy: everyone}},
		"allow-all":  {true, Options{Authz: Authz{AllowAll: true}}},
		"one person": {false, Options{}},
	} {
		t.Run(name, func(t *testing.T) {
			a, _ := fakeApp(t, &fakeAuth{people: c.people}, c.opts)
			if err := a.authFailure(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestTheAuthHostCarriesTheDeclaredRolesAndTheAuthClosesWithTheModules(t *testing.T) {
	f := &fakeAuth{}
	a, _ := fakeApp(t, f, Options{Title: "Keys", WebToken: "s3cret"})
	if f.attached.Title != "Keys" || f.attached.WebToken != "s3cret" || f.attached.Superuser != DefaultAdminRole().Name || len(f.attached.Roles) != 2 {
		t.Fatalf("host = %+v", f.attached)
	}
	a.stopModules()
	if !f.closed {
		t.Fatal("stopping the modules left the auth open")
	}
}

func TestAnAuthEndingASessionTellsTheSocketAndClosesItWith4401(t *testing.T) {
	f := &fakeAuth{}
	_, ts := fakeApp(t, f, Options{})
	c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(ts.URL, "http")+"/ipc", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	wsSend(t, c, webview.Message{ID: "1", Kind: "command", Name: "sys:auth:me", State: "start"})
	if m := wsRecv(t, c); m.State != "done" {
		t.Fatalf("me = %+v", m)
	}
	f.mu.Lock()
	end := f.end
	f.mu.Unlock()
	if end == nil {
		t.Fatal("the socket was not handed to the auth to watch")
	}
	end()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	var told bool
	for {
		_, raw, err := c.ReadMessage()
		if ce, ok := errors.AsType[*websocket.CloseError](err); ok {
			if ce.Code != closeSessionEnded || !told {
				t.Fatalf("closed with %d, told first: %v", ce.Code, told)
			}
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		told = told || strings.Contains(string(raw), "sys:auth:expired")
	}
}

func TestAStepUpOverTheWebAsksTheAuthWhereToSignInAndAWindowDoesNot(t *testing.T) {
	t.Setenv("SCORIX_AUTHZ_MODE", "")
	f := &fakeAuth{}
	a, _ := fakeApp(t, f, Options{Policy: kernel.PolicyFunc(func(context.Context, kernel.Principal, string) error { return nil })})
	a.Rule("doc:edit", kernel.Rule{Acr: "mfa"})
	web := caller(context.Background(), kernel.ViaWebSocket, someone)
	_, err := a.reg.Invoke(web, "doc:edit", nil)
	if fe, ok := errors.AsType[*fault.Error](err); !ok || fe.Code != fault.CodeStepUp || fe.Details["login"] != "/elsewhere/login" {
		t.Fatalf("web step-up: %v", err)
	}
	_, err = a.reg.Invoke(caller(context.Background(), kernel.ViaIPC, someone), "doc:edit", nil)
	if fe, ok := errors.AsType[*fault.Error](err); !ok || fe.Code != fault.CodeStepUp || fe.Details["login"] != nil {
		t.Fatalf("window step-up: %v", err)
	}
	if f.stepUps != 1 {
		t.Fatalf("the auth was asked %d times, want once", f.stepUps)
	}
}

func TestADeniedCallIsToldToTheAuthAndItsAuditRecordKeptThere(t *testing.T) {
	t.Setenv("SCORIX_AUTHZ_MODE", "")
	f := &fakeAuth{}
	nobody := kernel.PolicyFunc(func(context.Context, kernel.Principal, string) error {
		return fault.New(fault.CodeDenied, "no")
	})
	var appAudit []string
	a, _ := fakeApp(t, f, Options{Policy: nobody, Audit: func(_ context.Context, r kernel.Audit) { appAudit = append(appAudit, r.Procedure) }})
	if _, err := a.reg.Invoke(caller(context.Background(), kernel.ViaWebSocket, someone), "doc:edit", nil); fault.CodeOf(err) != fault.CodeDenied {
		t.Fatalf("err = %v", err)
	}
	if len(f.denied) != 1 || f.denied[0] != "doc:edit doc.edit" || len(f.audited) != 1 || len(appAudit) != 1 {
		t.Fatalf("denied %v, auth audit %v, app audit %v", f.denied, f.audited, appAudit)
	}
}

func TestTheTokenAuthTurnsTheTokenLinkIntoACookieAndRefusesStrangers(t *testing.T) {
	a, err := New(Options{URL: "scorix://app/index.html", WebToken: "s3cret", Auth: &tokenAuth{}})
	if err != nil {
		t.Fatal(err)
	}
	a.Serve("scorix", fstest.MapFS{"index.html": {Data: []byte("<html></html>")}})
	ts := httptest.NewServer(a.Handler())
	defer ts.Close()
	if err := a.refuseOpenWeb("0.0.0.0:80"); err != nil {
		t.Fatalf("a web token counts as sign-in: %v", err)
	}
	noFollow := ts.Client()
	noFollow.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := noFollow.Get(ts.URL + "/?token=s3cret")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	var cookie string
	for _, c := range res.Cookies() {
		if c.Name == webTokenCookie && c.HttpOnly {
			cookie = c.Name + "=" + c.Value
		}
	}
	if res.StatusCode != http.StatusSeeOther || cookie == "" || strings.Contains(res.Header.Get("Location"), "token") {
		t.Fatalf("status %d, cookie %q, location %q", res.StatusCode, cookie, res.Header.Get("Location"))
	}
	for hdr, want := range map[string]int{cookie: http.StatusOK, "": http.StatusUnauthorized, webTokenCookie + "=nope": http.StatusUnauthorized} {
		req, _ := http.NewRequest("GET", ts.URL+"/", nil)
		if hdr != "" {
			req.Header.Set("Cookie", hdr)
		}
		res, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != want {
			t.Errorf("cookie %q: %d, want %d", hdr, res.StatusCode, want)
		}
	}
}

func TestWithoutTheAuthModuleASignInVariableStopsWebModeAndNamesTheModule(t *testing.T) {
	t.Setenv("SCORIX_WEB_INSECURE", "1")
	t.Setenv("SCORIX_WEB_PORT", "8080")
	t.Setenv("SCORIX_WEB_LOCAL", "")
	plain, err := New(Options{URL: "scorix://app/index.html"})
	if err != nil {
		t.Fatal(err)
	}
	if err := plain.refuseOpenWeb("127.0.0.1:0"); err != nil {
		t.Fatalf("variables that sign nobody in, or set empty, stopped web mode: %v", err)
	}
	t.Setenv("SCORIX_WEB_LOCAL", "1")
	t.Setenv("SCORIX_WEB_PEERS", "203.0.113.6=ana")
	a, err := New(Options{URL: "scorix://app/index.html", WebToken: "s3cret"})
	if err != nil {
		t.Fatal(err)
	}
	a.Serve("scorix", fstest.MapFS{"index.html": {Data: []byte("<html></html>")}})
	ts := httptest.NewServer(a.Handler())
	defer ts.Close()
	err = a.refuseOpenWeb("127.0.0.1:0")
	for _, want := range []string{"SCORIX_WEB_LOCAL", "SCORIX_WEB_PEERS", "github.com/tradalab/scorix/auth"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("the refusal does not name %s: %v", want, err)
		}
	}
	if strings.Contains(err.Error(), "SCORIX_WEB_INSECURE") || strings.Contains(err.Error(), "SCORIX_WEB_PORT") {
		t.Fatalf("the refusal blames a variable that signs nobody in: %v", err)
	}
	res, err := http.Get(ts.URL + "/?token=s3cret")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusInternalServerError {
		t.Fatalf("a page loaded while the sign-in it was told to use is missing: %d", res.StatusCode)
	}
}

func TestAPermissiveOrDisabledAuthzModeRefusesToStartWhilePeopleSignIn(t *testing.T) {
	roles := []authz.Role{{Name: "editor", Permissions: []string{"doc.edit"}}}
	for _, mode := range []string{"permissive", "disabled"} {
		t.Setenv("SCORIX_AUTHZ_MODE", mode)
		t.Setenv("SCORIX_AUTHZ_MODE_UNSAFE", "")
		a, _ := fakeApp(t, &fakeAuth{people: true}, Options{Authz: Authz{Engine: denyEngine{}, Roles: roles}})
		if err := a.authFailure(); err == nil || !strings.Contains(err.Error(), "SCORIX_AUTHZ_MODE_UNSAFE=1") {
			t.Fatalf("%s: web mode started: %v", mode, err)
		}
		if a, _ := fakeApp(t, &fakeAuth{people: true}, Options{Authz: Authz{Engine: denyEngine{}, Roles: roles, UnsafeMode: true}}); a.authFailure() != nil {
			t.Fatalf("%s with UnsafeMode: %v", mode, a.authFailure())
		}
		if a, _ := fakeApp(t, &fakeAuth{}, Options{Authz: Authz{Engine: denyEngine{}, Roles: roles}}); a.authFailure() != nil {
			t.Fatalf("%s with one person: %v", mode, a.authFailure())
		}
		t.Setenv("SCORIX_AUTHZ_MODE_UNSAFE", "1")
		if a, _ := fakeApp(t, &fakeAuth{people: true}, Options{Authz: Authz{Engine: denyEngine{}, Roles: roles}}); a.authFailure() != nil {
			t.Fatalf("%s with SCORIX_AUTHZ_MODE_UNSAFE=1: %v", mode, a.authFailure())
		}
	}
}

func TestAnAuthCannotHandAWebCallerTheDeviceMark(t *testing.T) {
	_, ts := fakeApp(t, &fakeAuth{forge: true}, Options{})
	c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(ts.URL, "http")+"/ipc", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	wsSend(t, c, webview.Message{ID: "1", Kind: "command", Name: "sys:cli:status", State: "start"})
	if m := wsRecv(t, c); m.State != "error" || m.ErrorCode != fault.CodeDenied {
		t.Fatalf("a web caller the Auth marked at the device ran a device command: %+v", m)
	}
}

func TestAnEngineOrDecisionCheckOfTheAuthThatNoDeciderWouldUseStopsStartup(t *testing.T) {
	t.Setenv("SCORIX_AUTHZ_MODE", "")
	everyone := kernel.PolicyFunc(func(context.Context, kernel.Principal, string) error { return nil })
	mfa := func(context.Context, authz.Decision) error { return nil }
	for name, c := range map[string]struct {
		parts AuthzParts
		opts  Options
		want  string
	}{
		"a policy and the Auth's engine":         {AuthzParts{Engine: &grantEngine{}}, Options{Policy: everyone}, "engine the app's Auth keeps"},
		"the app's engine and the Auth's engine": {AuthzParts{Engine: &grantEngine{}}, Options{Authz: Authz{Engine: &grantEngine{}}}, "engine the app's Auth returned"},
		"a policy and a decision check":          {AuthzParts{Allowed: mfa}, Options{Policy: everyone}, "check would never run"},
		"no engine and a decision check":         {AuthzParts{Allowed: mfa}, Options{}, "check would never run"},
	} {
		t.Run(name, func(t *testing.T) {
			a, _ := fakeApp(t, &fakeAuth{parts: c.parts}, c.opts)
			if err := a.authFailure(); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("started with a part no decider uses: %v", err)
			}
		})
	}
	a, _ := fakeApp(t, &fakeAuth{parts: AuthzParts{Allowed: mfa}}, Options{Authz: Authz{Engine: &grantEngine{}}})
	if err := a.authFailure(); err != nil && strings.Contains(err.Error(), "would never") {
		t.Fatalf("a decision check over the app's engine was refused: %v", err)
	}
}

func TestSuperuserAsksTheGatesDeciderAndRefusesALimitedCredential(t *testing.T) {
	t.Setenv("SCORIX_AUTHZ_MODE", "")
	var stepUp bool
	parts := AuthzParts{
		Subject: func(_ context.Context, p kernel.Principal) (map[string]any, error) {
			if p == someone {
				return map[string]any{"roles": []string{DefaultAdminRole().Name}}, nil
			}
			return nil, nil
		},
		Allowed: func(context.Context, authz.Decision) error {
			if stepUp {
				return fault.New(fault.CodeStepUp, "mfa")
			}
			return nil
		},
	}
	a, _ := fakeApp(t, &fakeAuth{parts: parts}, Options{Authz: Authz{Engine: &grantEngine{}}})
	if a.Authz() == nil {
		t.Fatalf("no authorizer: %v", a.authFailure())
	}
	remote := func(p kernel.Principal) context.Context {
		return kernel.WithVia(kernel.WithPrincipal(context.Background(), p), kernel.ViaWebSocket)
	}
	if held, err := a.Superuser(remote(someone)); !held || err != nil {
		t.Fatalf("the holder of the superuser role: %v %v", held, err)
	}
	if held, _ := a.Superuser(remote(kernel.Principal{Kind: kernel.User, ID: "nobody"})); held {
		t.Fatal("a caller without the role is the superuser")
	}
	if held, _ := a.Superuser(kernel.WithAbilities(remote(someone), []string{"doc.edit"})); held {
		t.Fatal("a credential limited to doc.edit carries the superuser role")
	}
	if held, _ := a.Superuser(caller(context.Background(), kernel.ViaIPC, LocalPrincipal())); !held {
		t.Fatal("the person at this device is not the superuser")
	}
	stepUp = true
	if held, err := a.Superuser(remote(someone)); held || fault.CodeOf(err) != fault.CodeStepUp {
		t.Fatalf("the decider's check on the superuser decision was skipped: %v %v", held, err)
	}
}
