package auth

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/gorilla/websocket"

	"github.com/tradalab/scorix/app"
	"github.com/tradalab/scorix/auth/internal/web"
	"github.com/tradalab/scorix/webtoken"
	"github.com/tradalab/scorix/webview"
)

func wsSend(t *testing.T, c *websocket.Conn, m webview.Message) {
	t.Helper()
	raw, _ := json.Marshal(m)
	if err := c.WriteMessage(websocket.TextMessage, raw); err != nil {
		t.Fatal(err)
	}
}

func wsRecv(t *testing.T, c *websocket.Conn) webview.Message {
	t.Helper()
	_, raw, err := c.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	var m webview.Message
	_ = json.Unmarshal(raw, &m)
	return m
}

func TestWebTokenGate(t *testing.T) {
	a, err := newApp(app.Options{URL: "scorix://app/index.html", WebToken: "s3cret"})
	if err != nil {
		t.Fatal(err)
	}
	a.Serve("scorix", fstest.MapFS{
		"index.html": {Data: []byte("<html><head></head><body>hi</body></html>")},
	})
	ts := httptest.NewServer(a.Handler())
	defer ts.Close()

	res, err := ts.Client().Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != 401 {
		t.Fatalf("asset without token: status=%d, want 401", res.StatusCode)
	}
	if _, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(ts.URL, "http")+"/ipc", nil); err == nil {
		t.Fatal("ws without token must fail")
	}

	res2, _ := ts.Client().Get(ts.URL + "/?token=wrong")
	_ = res2.Body.Close()
	if res2.StatusCode != 401 {
		t.Fatalf("asset with wrong token: status=%d, want 401", res2.StatusCode)
	}

	noFollow := ts.Client()
	noFollow.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res3, err := noFollow.Get(ts.URL + "/?token=s3cret&tab=2")
	if err != nil {
		t.Fatal(err)
	}
	_ = res3.Body.Close()
	if res3.StatusCode != http.StatusSeeOther || res3.Header.Get("Location") != "/?tab=2" || res3.Header.Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("asset with token: status=%d location=%q, want a redirect that drops the token", res3.StatusCode, res3.Header.Get("Location"))
	}
	var cookie string
	for _, c := range res3.Cookies() {
		if c.Name == web.NewCookies("scorix").Session(false) {
			cookie = c.Value
		}
		if c.Value == "s3cret" {
			t.Fatalf("the token itself went into cookie %s", c.Name)
		}
	}
	if cookie == "" {
		t.Fatalf("session cookie not set: %v", res3.Cookies())
	}

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ipc"
	for _, hdr := range []string{web.NewCookies("scorix").Session(false) + "=" + cookie, webtoken.LegacyCookie + "=s3cret"} {
		c1, _, err := websocket.DefaultDialer.Dial(wsURL, map[string][]string{"Cookie": {hdr}})
		if err != nil {
			t.Fatalf("ws with cookie %s: %v", hdr, err)
		}
		_ = c1.Close()
	}
	c2, _, err := websocket.DefaultDialer.Dial(wsURL, map[string][]string{"Authorization": {"Bearer s3cret"}})
	if err != nil {
		t.Fatalf("ws with bearer: %v", err)
	}
	_ = c2.Close()
}

func TestAStaleSessionCookieDoesNotHideAGoodWebToken(t *testing.T) {
	a, err := newApp(app.Options{URL: "scorix://app/index.html", WebToken: "s3cret"})
	if err != nil {
		t.Fatal(err)
	}
	a.Serve("scorix", fstest.MapFS{"index.html": {Data: []byte("<html><body>hi</body></html>")}})
	ts := httptest.NewServer(a.Handler())
	defer ts.Close()
	stale := web.NewCookies("scorix").Session(false) + "=from-before-a-restart"
	for name, h := range map[string]http.Header{
		"bearer":     {"Cookie": {stale}, "Authorization": {"Bearer s3cret"}},
		"old cookie": {"Cookie": {stale + "; " + webtoken.LegacyCookie + "=s3cret"}},
	} {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/", nil)
		req.Header = h
		res, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Errorf("%s with a stale session cookie: %d", name, res.StatusCode)
		}
	}
}
