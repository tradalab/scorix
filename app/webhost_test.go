package app

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

func hostApp(t *testing.T, opts Options, port string) (*App, http.Handler) {
	t.Helper()
	opts.URL = "scorix://app/index.html"
	a, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	a.Serve("scorix", fstest.MapFS{"index.html": {Data: []byte("<html></html>")}})
	a.webPort = port
	h := a.Handler()
	t.Cleanup(a.stopModules)
	return a, h
}

func statusFor(h http.Handler, host, path string, secure bool) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, path, nil)
	r.Host = host
	if secure {
		r.TLS = &tls.ConnectionState{}
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestARebindingHostNameIsRefusedOnLoopback(t *testing.T) {
	t.Setenv("SCORIX_WEB_HOSTS", "")
	t.Setenv("SCORIX_WEB_ORIGIN", "")
	_, h := hostApp(t, Options{}, "8080")
	for host, want := range map[string]int{
		"127.0.0.1:8080":        http.StatusOK,
		"localhost:8080":        http.StatusOK,
		"[::1]:8080":            http.StatusOK,
		"attacker.example:8080": http.StatusMisdirectedRequest,
		"attacker.example":      http.StatusMisdirectedRequest,
		"127.0.0.1:9999":        http.StatusMisdirectedRequest,
		"":                      http.StatusMisdirectedRequest,
	} {
		for _, path := range []string{"/", "/ipc"} {
			got := statusFor(h, host, path, false).Code
			if path == "/ipc" && want == http.StatusOK {
				continue
			}
			if got != want {
				t.Errorf("Host %q %s: %d, want %d", host, path, got, want)
			}
		}
	}
}

func TestWebModeAnswersOnlyTheConfiguredHostNames(t *testing.T) {
	t.Setenv("SCORIX_WEB_HOSTS", "app.example.com, *.corp.test")
	t.Setenv("SCORIX_WEB_ORIGIN", "https://public.example.org")
	_, h := hostApp(t, Options{WebHosts: []string{"intra.lan:8443"}}, "")
	for host, want := range map[string]int{
		"app.example.com":        http.StatusOK,
		"a.b.corp.test:443":      http.StatusOK,
		"public.example.org":     http.StatusOK,
		"intra.lan:8443":         http.StatusOK,
		"intra.lan":              http.StatusMisdirectedRequest,
		"corp.test.evil.example": http.StatusMisdirectedRequest,
		"10.0.0.5:8080":          http.StatusOK,
		"127.0.0.1:1234":         http.StatusOK,
	} {
		if got := statusFor(h, host, "/", false).Code; got != want {
			t.Errorf("Host %q: %d, want %d", host, got, want)
		}
	}
}

func TestAnyHostNameNeedsASignIn(t *testing.T) {
	t.Setenv("SCORIX_WEB_HOSTS", "*")
	a, h := hostApp(t, Options{}, "")
	if err := a.authFailure(); err == nil || !strings.Contains(err.Error(), "SCORIX_WEB_HOSTS=*") {
		t.Fatalf("web mode with no sign-in took any host name: %v", err)
	}
	if got := statusFor(h, "127.0.0.1", "/", false).Code; got != http.StatusInternalServerError {
		t.Fatalf("a page loaded: %d", got)
	}
	signed, h := hostApp(t, Options{WebToken: "s3cret"}, "")
	if err := signed.authFailure(); err != nil {
		t.Fatal(err)
	}
	if got := statusFor(h, "anything.example", "/", false).Code; got == http.StatusMisdirectedRequest {
		t.Fatal("* behind a token still refused a name")
	}
}

func TestANetworkAddressNeedsAHostNameToStart(t *testing.T) {
	t.Setenv("SCORIX_WEB_HOSTS", "")
	t.Setenv("SCORIX_WEB_ORIGIN", "")
	a, err := New(Options{URL: "scorix://app/index.html", WebToken: "s3cret"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.prepareAuth(); err != nil {
		t.Fatal(err)
	}
	if err := a.refuseUnnamedHosts("0.0.0.0:8080"); err == nil || !strings.Contains(err.Error(), "SCORIX_WEB_ORIGIN") {
		t.Fatalf("err = %v", err)
	}
	if err := a.refuseUnnamedHosts("127.0.0.1:8080"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SCORIX_WEB_ORIGIN", "https://app.example.com")
	if err := a.refuseUnnamedHosts("0.0.0.0:8080"); err != nil {
		t.Fatal(err)
	}
}

func TestAnHTTPSResponseCarriesHSTSAndPlainHTTPNone(t *testing.T) {
	t.Setenv("SCORIX_WEB_HSTS", "")
	_, h := hostApp(t, Options{}, "")
	if got := statusFor(h, "127.0.0.1", "/", true).Header().Get("Strict-Transport-Security"); got != "max-age=31536000" {
		t.Fatalf("https: %q", got)
	}
	if got := statusFor(h, "127.0.0.1", "/", false).Header().Get("Strict-Transport-Security"); got != "" {
		t.Fatalf("plain http: %q", got)
	}
	_, off := hostApp(t, Options{HSTS: "off"}, "")
	if got := statusFor(off, "127.0.0.1", "/", true).Header().Get("Strict-Transport-Security"); got != "" {
		t.Fatalf("off: %q", got)
	}
	t.Setenv("SCORIX_WEB_HSTS", "max-age=60; includeSubDomains")
	_, env := hostApp(t, Options{}, "")
	if got := statusFor(env, "127.0.0.1", "/", true).Header().Get("Strict-Transport-Security"); got != "max-age=60; includeSubDomains" {
		t.Fatalf("env: %q", got)
	}
	t.Setenv("SCORIX_WEB_HSTS", "forever")
	bad, _ := hostApp(t, Options{}, "")
	if err := bad.authFailure(); err == nil || !strings.Contains(err.Error(), "SCORIX_WEB_HSTS") {
		t.Fatalf("a bad SCORIX_WEB_HSTS started: %v", err)
	}
}

func TestTheWebTokenCookieIsSecureBehindALocalTLSProxyButNotForAnyPeerSayingSo(t *testing.T) {
	for _, c := range []struct {
		peer, proto string
		want        bool
	}{
		{"127.0.0.1:5000", "https", true},
		{"127.0.0.1:5000", "http", false},
		{"127.0.0.1:5000", "", false},
		{"203.0.113.9:5000", "https", false},
	} {
		r := httptest.NewRequest(http.MethodGet, "http://app.example/?token=s", nil)
		r.RemoteAddr = c.peer
		if c.proto != "" {
			r.Header.Set("X-Forwarded-Proto", c.proto)
		}
		w := httptest.NewRecorder()
		if err := (&tokenAuth{secret: "s"}).StartSession(w, r, r.Context()); err != nil {
			t.Fatal(err)
		}
		cs := w.Result().Cookies()
		if len(cs) != 1 || cs[0].Secure != c.want {
			t.Errorf("%s X-Forwarded-Proto %q: cookies %v, want Secure %v", c.peer, c.proto, cs, c.want)
		}
	}
}

func TestForwardedHeadersCountOnlyFromTheTrustedProxies(t *testing.T) {
	hsts := func(h http.Handler, peer string) bool {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Host, r.RemoteAddr = "127.0.0.1", peer
		r.Header.Set("X-Forwarded-Proto", "https")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Header().Get("Strict-Transport-Security") != ""
	}
	for _, name := range []string{"SCORIX_TRUSTED_PROXIES", "SCORIX_CLIENT_IP_PROXIES", "SCORIX_WEB_TRUSTED_PROXIES"} {
		t.Setenv(name, "")
	}
	_, none := hostApp(t, Options{}, "")
	if !hsts(none, "127.0.0.1:5000") || hsts(none, "203.0.113.9:5000") {
		t.Fatal("with no proxy configured, only a loopback peer's X-Forwarded-Proto counts")
	}
	for _, name := range []string{"SCORIX_TRUSTED_PROXIES", "SCORIX_CLIENT_IP_PROXIES", "SCORIX_WEB_TRUSTED_PROXIES"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, "203.0.113.0/24")
			_, h := hostApp(t, Options{}, "")
			if !hsts(h, "203.0.113.9:5000") || hsts(h, "127.0.0.1:5000") || hsts(h, "198.51.100.1:5000") {
				t.Fatalf("%s: forwarded headers counted from outside the list", name)
			}
		})
	}
}

func TestALoopbackPeerCannotNameAnotherHostInXForwardedHost(t *testing.T) {
	t.Setenv("SCORIX_WEB_ORIGIN", "")
	get := func(h http.Handler, host, forwarded string) int {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Host, r.RemoteAddr = host, "127.0.0.1:5000"
		if forwarded != "" {
			r.Header.Set("X-Forwarded-Host", forwarded)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	for _, proxies := range []string{"", "127.0.0.0/8"} {
		t.Setenv("SCORIX_TRUSTED_PROXIES", proxies)
		t.Setenv("SCORIX_WEB_HOSTS", "app.example.com")
		_, h := hostApp(t, Options{}, "8080")
		for _, c := range []struct {
			name, host, forwarded string
			want                  int
		}{
			{"a rebinding page forging the forwarded host", "attacker.example:8080", "localhost:8080", http.StatusMisdirectedRequest},
			{"a proxy that keeps the public Host", "app.example.com", "app.example.com", http.StatusOK},
			{"a proxy that keeps the public Host and forwards none", "app.example.com", "", http.StatusOK},
			{"a proxy that rewrites Host", "127.0.0.1:8080", "app.example.com", http.StatusOK},
			{"a proxy forwarding a name nobody configured", "127.0.0.1:8080", "attacker.example", http.StatusMisdirectedRequest},
		} {
			if got := get(h, c.host, c.forwarded); got != c.want {
				t.Errorf("proxies %q, %s: %d, want %d", proxies, c.name, got, c.want)
			}
		}
	}
}

func TestALoopbackOriginOnAnotherPortIsAnsweredAtThatPortOnly(t *testing.T) {
	for _, origin := range []string{"http://localhost:3000", "http://127.0.0.1:3000", "http://[::1]:3000"} {
		t.Run(origin, func(t *testing.T) {
			t.Setenv("SCORIX_WEB_HOSTS", "")
			t.Setenv("SCORIX_WEB_ORIGIN", origin)
			a, err := New(Options{})
			if err != nil {
				t.Fatal(err)
			}
			g, _, err := a.webGuard("8080")
			if err != nil {
				t.Fatal(err)
			}
			host := strings.TrimPrefix(origin, "http://")
			name := strings.TrimSuffix(host, ":3000")
			for h, want := range map[string]bool{host: true, name + ":8080": true, name + ":3001": false, name: false} {
				if g.allows(h) != want {
					t.Errorf("Host %s answered: %v, want %v", h, !want, want)
				}
			}
		})
	}
}
