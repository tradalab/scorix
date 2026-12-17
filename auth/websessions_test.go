package auth

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/tradalab/scorix/app"
	"github.com/tradalab/scorix/auth/internal/web"
)

func TestWebSessionsSurviveARestartWithTheSQLStore(t *testing.T) {
	t.Setenv("SCORIX_WEB_SESSIONS", "")
	dsn := filepath.Join(t.TempDir(), "app.db")
	boot := func() *httptest.Server {
		a, err := newApp(app.Options{URL: "scorix://app/index.html", WebToken: "s3cret"})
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
		return ts
	}
	first := boot()
	noFollow := first.Client()
	noFollow.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := noFollow.Get(first.URL + "/?token=s3cret")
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
	if cookie == "" {
		t.Fatal("the token sign-in set no session cookie")
	}
	first.Close()
	second := boot()
	res, err = second.Client().Do(&http.Request{Method: "GET", URL: mustURL(t, second.URL+"/"), Header: http.Header{"Cookie": {cookie}}})
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("a session from before the restart was refused: %d", res.StatusCode)
	}
}

func TestAnUnknownWebSessionsStoreStopsWebModeNamingTheVariable(t *testing.T) {
	t.Setenv("SCORIX_WEB_SESSIONS", "redis")
	a, err := newApp(app.Options{URL: "scorix://app/index.html"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.RunWeb("127.0.0.1:0"); err == nil || !strings.Contains(err.Error(), "SCORIX_WEB_SESSIONS") {
		t.Fatalf("err = %v", err)
	}
}

func TestSQLWebSessionsWithoutTheSQLModuleStopWebMode(t *testing.T) {
	t.Setenv("SCORIX_WEB_SESSIONS", "sql")
	a, err := newApp(app.Options{URL: "scorix://app/index.html"})
	if err != nil {
		t.Fatal(err)
	}
	a.prepareWebSessions()
	if err := a.web().err; err == nil || !strings.Contains(err.Error(), "SCORIX_WEB_SESSIONS=sql") {
		t.Fatalf("err = %v", err)
	}
}
