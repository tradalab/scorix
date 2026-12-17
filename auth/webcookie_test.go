package auth

import (
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/tradalab/scorix/app"
)

func tokenApp(t *testing.T, opts app.Options, web *WebAuth) *httptest.Server {
	t.Helper()
	opts.URL, opts.WebToken = "scorix://app/index.html", "s3cret"
	a, err := newAppWith(opts, Options{Web: web})
	if err != nil {
		t.Fatal(err)
	}
	a.Serve("scorix", fstest.MapFS{"index.html": {Data: []byte("<html></html>")}})
	ts := httptest.NewServer(a.Handler())
	t.Cleanup(ts.Close)
	return ts
}

func TestTwoAppsOnOneHostKeepSeparateSessionCookies(t *testing.T) {
	t.Setenv("SCORIX_WEB_SESSIONS", "")
	t.Setenv("SCORIX_WEB_COOKIE_NAME", "")
	acme := tokenApp(t, app.Options{Identifier: "com.acme.keys"}, nil)
	beta := tokenApp(t, app.Options{Identifier: "Beta Board"}, nil)
	jar, _ := cookiejar.New(nil)
	browser := &http.Client{Jar: jar}
	get := func(ts *httptest.Server, path string) int {
		t.Helper()
		res, err := browser.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		return res.StatusCode
	}
	if get(acme, "/?token=s3cret") != http.StatusOK || get(beta, "/?token=s3cret") != http.StatusOK {
		t.Fatal("signing in to both apps failed")
	}
	host, _ := url.Parse(acme.URL)
	var names []string
	for _, c := range jar.Cookies(host) {
		names = append(names, c.Name)
	}
	if got := strings.Join(names, ","); !strings.Contains(got, "com.acme.keys_session") || !strings.Contains(got, "Beta_Board_session") {
		t.Fatalf("the browser holds cookies %q, want one session cookie per app", got)
	}
	if get(acme, "/") != http.StatusOK || get(beta, "/") != http.StatusOK {
		t.Fatal("signing in to the second app ended the session of the first")
	}
	pinned := tokenApp(t, app.Options{Identifier: "com.acme.keys"}, &WebAuth{CookieName: "acme-staging"})
	if get(pinned, "/") == http.StatusOK {
		t.Fatal("an app with its own CookieName took the session of another app")
	}
	if get(pinned, "/?token=s3cret") != http.StatusOK || cookieNamed(jar, pinned.URL, "acme-staging_session") == "" {
		t.Fatal("CookieName did not name the session cookie")
	}
}

func cookieNamed(jar http.CookieJar, base, name string) string {
	u, _ := url.Parse(base)
	for _, c := range jar.Cookies(u) {
		if c.Name == name {
			return c.Value
		}
	}
	return ""
}

func TestACookieNameThatIsNoCookieTokenStopsWebMode(t *testing.T) {
	for _, bad := range []string{"__Host-acme", "acme app", "acme;x"} {
		env := map[string]string{"SCORIX_WEB_COOKIE_NAME": bad}
		if _, err := webAuthFrom(func(k string) string { return env[k] }, nil); err == nil || !strings.Contains(err.Error(), "SCORIX_WEB_COOKIE_NAME") {
			t.Fatalf("SCORIX_WEB_COOKIE_NAME=%q: err = %v", bad, err)
		}
	}
}
