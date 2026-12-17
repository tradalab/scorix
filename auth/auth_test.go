package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/gorilla/websocket"

	"github.com/tradalab/scorix/app"
	"github.com/tradalab/scorix/auth/internal/web"
	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/internal/ipc"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/webview"
)

type seen struct {
	who kernel.Principal
	via kernel.Via
}

func ruledApp(t *testing.T, opt app.Options) (*appAuth, *seen) {
	t.Helper()
	opt.URL = "scorix://app/index.html"
	a, err := newApp(opt)
	if err != nil {
		t.Fatal(err)
	}
	s := &seen{}
	a.Command("keys:flush", func(ctx context.Context, _ json.RawMessage, _ ipc.Stream) (any, error) {
		s.who, _ = kernel.PrincipalFrom(ctx)
		s.via = kernel.ViaFrom(ctx)
		return "flushed", nil
	})
	a.Rule("keys:flush", kernel.Rule{Effect: kernel.EffectDestructive, Permission: "keys.admin", Audit: true})
	a.Command("keys:get", func(context.Context, json.RawMessage, ipc.Stream) (any, error) { return "v", nil })
	a.Rule("keys:get", kernel.Rule{Effect: kernel.EffectReadonly})
	return a, s
}

func TestLoggingOutClosesEverySocketOfThatSessionWith4401(t *testing.T) {
	a, err := newApp(app.Options{URL: "scorix://app/index.html", WebToken: "s3cret"})
	if err != nil {
		t.Fatal(err)
	}
	a.Serve("scorix", fstest.MapFS{"index.html": {Data: []byte("<html><head></head><body>hi</body></html>")}})
	ts := httptest.NewServer(a.Handler())
	defer ts.Close()
	noFollow := ts.Client()
	noFollow.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := noFollow.Get(ts.URL + "/?token=s3cret")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	var cookie string
	for _, c := range res.Cookies() {
		if c.Name == web.NewCookies("scorix").Session(false) {
			cookie = c.Name + "=" + c.Value
		}
	}
	dial := func() *websocket.Conn {
		c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(ts.URL, "http")+"/ipc", http.Header{"Cookie": {cookie}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	tab1, tab2 := dial(), dial()
	wsSend(t, tab1, webview.Message{ID: "1", Kind: "command", Name: "sys:auth:sessions", State: "start"})
	var list []webSession
	if m := wsRecv(t, tab1); m.State != "done" || json.Unmarshal(m.Data, &list) != nil || len(list) != 1 || !list[0].Current {
		t.Fatalf("sessions = %+v", m)
	}
	wsSend(t, tab1, webview.Message{ID: "2", Kind: "command", Name: "sys:auth:logout", State: "start"})
	_ = tab2.SetReadDeadline(time.Now().Add(5 * time.Second))
	var expired bool
	for {
		_, raw, err := tab2.ReadMessage()
		if ce, ok := errors.AsType[*websocket.CloseError](err); ok {
			if ce.Code != 4401 || !expired {
				t.Fatalf("closed with %d, told first: %v", ce.Code, expired)
			}
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		expired = expired || strings.Contains(string(raw), "sys:auth:expired")
	}
	res, _ = ts.Client().Do(&http.Request{Method: "GET", URL: mustURL(t, ts.URL+"/"), Header: http.Header{"Cookie": {cookie}}})
	_ = res.Body.Close()
	if res.StatusCode != 401 {
		t.Fatalf("a logged-out cookie loaded the page: %d", res.StatusCode)
	}
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestWebRolesGiveTheCallerDeclaredRolesWhenTheAppSetsNoEngine(t *testing.T) {
	t.Setenv("SCORIX_WEB_ROLES", "*:reader")
	a, _ := ruledApp(t, app.Options{Authz: app.Authz{Superuser: "admin", Roles: []authz.Role{
		{Name: "reader", Permissions: []string{"keys.read"}},
		{Name: "admin", Permissions: []string{"keys.admin"}},
	}}})
	a.Rule("keys:get", kernel.Rule{Effect: kernel.EffectReadonly, Permission: "keys.read"})
	if err := a.startAuthz(true); err != nil {
		t.Fatal(err)
	}
	ctx := caller(context.Background(), kernel.ViaWebSocket, kernel.Principal{Kind: kernel.User, ID: "ana"})
	if _, err := a.invoke(ctx, "keys:flush", nil); fault.CodeOf(err) != fault.CodeDenied {
		t.Fatalf("keys.admin with only the reader role: %v", err)
	}
	if _, err := a.invoke(ctx, "keys:get", nil); err != nil {
		t.Fatalf("keys.read with the reader role: %v", err)
	}
}

func TestWithASignInPageABrowserIsSentThereAndASocketIsRefused(t *testing.T) {
	file := filepath.Join(t.TempDir(), "htpasswd")
	if err := os.WriteFile(file, []byte("ana:$2y$04$abcdefghijklmnopqrstuuAbCdEfGhIjKlMnOpQrStUvWxYz012\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SCORIX_WEB_HTPASSWD", file)
	a, err := newApp(app.Options{URL: "scorix://app/index.html"})
	if err != nil {
		t.Fatal(err)
	}
	a.Serve("scorix", fstest.MapFS{"index.html": {Data: []byte("<html></html>")}})
	ts := httptest.NewServer(a.Handler())
	defer ts.Close()
	if err := a.refuseOpenWeb("0.0.0.0:80"); err != nil {
		t.Errorf("a sign-in page counts as sign-in: %v", err)
	}
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, _ := http.NewRequest("GET", ts.URL+"/keys?db=2", nil)
	req.Header.Set("Accept", "text/html")
	res, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusFound || res.Header.Get("Location") != "/auth/login?next=%2Fkeys%3Fdb%3D2" {
		t.Fatalf("%d %s", res.StatusCode, res.Header.Get("Location"))
	}
	res, _ = c.Get(ts.URL + "/auth/login")
	_ = res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("the sign-in page itself: %d", res.StatusCode)
	}
	if _, res, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(ts.URL, "http")+"/ipc", nil); err == nil || res.StatusCode != 401 {
		t.Fatal("a socket with no session got in")
	}
}
