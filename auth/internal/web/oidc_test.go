package web

import (
	"context"
	"crypto/tls"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/memory"
	"github.com/tradalab/scorix/kernel"
)

func oidcSite(t *testing.T, p *idp) *site {
	return newSite(t, Options{Providers: []Provider{p.provider()}})
}

func TestAnOIDCSignInEndsOnThePageAskedForWithTheGroupsAndMethods(t *testing.T) {
	p := newIdP(t)
	s := oidcSite(t, p)
	b := browserFor(t)
	code, got := read(t)(b.Get(s.URL + "/auth/login?next=/keys"))
	if code != 200 || got != "ana@example.com admins pwd,mfa /keys" {
		t.Fatalf("%d %q", code, got)
	}
	code, _ = read(t)(b.Get(s.URL + "/auth/login?next=//evil.example/x"))
	if code != 200 {
		t.Fatalf("a second sign-in: %d", code)
	}
	if live, err := s.sessions.Of(context.Background(), kernel.Principal{Kind: kernel.User, ID: "ana@example.com"}); err != nil || len(live) != 1 {
		t.Error("signing in again left the old session alive")
	}
}

func TestACallbackFromAnotherBrowserOrPlayedTwiceIsRefused(t *testing.T) {
	p := newIdP(t)
	s := oidcSite(t, p)
	starter := browserFor(t)
	starter.CheckRedirect = func(req *http.Request, _ []*http.Request) error {
		if req.URL.Path == "/auth/callback" {
			return http.ErrUseLastResponse
		}
		return nil
	}
	res, err := starter.Get(s.URL + "/auth/login")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	callback := res.Header.Get("Location")
	if code, _ := read(t)(browserFor(t).Get(callback)); code != http.StatusBadRequest {
		t.Fatalf("another browser finished the sign-in: %d", code)
	}
	starter.CheckRedirect = nil
	if code, _ := read(t)(starter.Get(callback)); code != 200 {
		t.Fatalf("the starting browser: %d", code)
	}
	if code, _ := read(t)(starter.Get(callback)); code != http.StatusBadRequest {
		t.Fatalf("the callback played twice: %d", code)
	}
}

func TestSignOutNeedsThisSiteAndContinuesToTheProvidersEndSessionFromAPage(t *testing.T) {
	p := newIdP(t)
	s := oidcSite(t, p)
	b := browserFor(t)
	read(t)(b.Get(s.URL + "/"))
	read(t)(b.Get(s.URL + "/auth/login"))
	post := func(origin string) *http.Response {
		req, _ := http.NewRequest("POST", s.URL+"/auth/logout", nil)
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		nb := *b
		nb.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		res, err := nb.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		return res
	}
	if res := post("https://evil.example"); res.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-site sign-out: %d", res.StatusCode)
	}
	res := post(s.URL)
	to, now := strings.CutPrefix(res.Header.Get("Refresh"), "0; url=")
	loc, _ := url.Parse(to)
	if res.StatusCode != http.StatusOK || !now || !strings.HasPrefix(to, p.URL+"/end?") || loc.Query().Get("id_token_hint") == "" {
		t.Fatalf("%d %q: a redirect here is stopped by form-action in the browser", res.StatusCode, to)
	}
	if code, _ := read(t)(b.Get(s.URL + "/")); code != http.StatusUnauthorized {
		t.Fatalf("still signed in after sign-out: %d", code)
	}
}

func TestABackChannelLogoutEndsThePersonsSessions(t *testing.T) {
	p := newIdP(t)
	s := oidcSite(t, p)
	b := browserFor(t)
	read(t)(b.Get(s.URL + "/auth/login"))
	send := func(tok string) int {
		res, err := http.PostForm(s.URL+"/auth/backchannel-logout", url.Values{"logout_token": {tok}})
		code, _ := body(t, res, err)
		return code
	}
	events := map[string]any{backchannelURI: map[string]any{}}
	for name, tok := range map[string]string{
		"no events":   p.sign(t, jwt.MapClaims{"aud": "web"}),
		"has a nonce": p.sign(t, jwt.MapClaims{"aud": "web", "events": events, "nonce": "n"}),
		"other aud":   p.sign(t, jwt.MapClaims{"aud": "other", "events": events}),
		"garbage":     "x.y.z",
	} {
		if code := send(tok); code != http.StatusBadRequest {
			t.Errorf("%s: %d", name, code)
		}
	}
	if code, _ := read(t)(b.Get(s.URL + "/")); code != 200 {
		t.Fatal("a refused logout token ended the session")
	}
	if code := send(p.logoutToken(t, "", nil)); code != 200 {
		t.Fatalf("logout: %d", code)
	}
	if code, _ := read(t)(b.Get(s.URL + "/")); code != http.StatusUnauthorized {
		t.Fatal("the session outlived its back-channel logout")
	}
}

func TestAStepUpAsksTheProviderAgainAndAStaleSignInIsRefused(t *testing.T) {
	p := newIdP(t)
	s := oidcSite(t, p)
	b := browserFor(t)
	b.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := b.Get(s.URL + "/auth/login?acr_values=mfa")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	loc, _ := url.Parse(res.Header.Get("Location"))
	if loc.Query().Get("acr_values") != "mfa" || loc.Query().Get("max_age") != "0" {
		t.Fatalf("step-up redirect %s", loc)
	}
	s.clock.add(pendingTimeout + time.Minute)
	res, err = b.Get(loc.String())
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	code, _ := read(t)(b.Get(res.Header.Get("Location")))
	if code != http.StatusBadRequest {
		t.Fatalf("a sign-in finished after it expired: %d", code)
	}
}

func TestSignOutTakesAFetchMetadataSameOriginAndRefusesCrossSite(t *testing.T) {
	p := newIdP(t)
	s := oidcSite(t, p)
	b := browserFor(t)
	b.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	for site, want := range map[string]int{"same-origin": http.StatusOK, "cross-site": http.StatusForbidden} {
		req, _ := http.NewRequest("POST", s.URL+"/auth/logout", nil)
		req.Header.Set("Sec-Fetch-Site", site)
		code, _ := read(t)(b.Do(req))
		if code != want {
			t.Errorf("%s: %d", site, code)
		}
	}
}

func TestLocalPathKeepsRedirectsOnTheSite(t *testing.T) {
	for in, want := range map[string]string{"/keys?db=1": "/keys?db=1", "//evil.example": "/", "/\\evil.example": "/", "https://evil.example": "/", "": "/", "keys": "/", "/\t/evil.example": "/", "/\n/evil.example": "/", "/a\\b": "/"} {
		if got := LocalPath(in); got != want {
			t.Errorf("%q = %q", in, got)
		}
	}
}

func TestCookiesAreSecureOverTLSOrBehindAnHTTPSProxyOnly(t *testing.T) {
	plain, _ := http.NewRequest("GET", "http://app/", nil)
	overTLS, _ := http.NewRequest("GET", "https://app/", nil)
	overTLS.TLS = &tls.ConnectionState{}
	proxied, _ := http.NewRequest("GET", "http://app/", nil)
	proxied.RemoteAddr = "127.0.0.1:5000"
	proxied.Header.Set("X-Forwarded-Proto", "https")
	spoofed, _ := http.NewRequest("GET", "http://app/", nil)
	spoofed.RemoteAddr = "203.0.113.9:5000"
	spoofed.Header.Set("X-Forwarded-Proto", "https")
	if secure(plain) || !secure(overTLS) || !secure(proxied) || secure(spoofed) {
		t.Fatalf("plain %v tls %v proxied %v spoofed %v", secure(plain), secure(overTLS), secure(proxied), secure(spoofed))
	}
	if origin(overTLS) != "https://app" || origin(plain) != "http://app" {
		t.Fatalf("%s %s", origin(overTLS), origin(plain))
	}
}

func TestANamedProviderReadsANestedGroupsClaim(t *testing.T) {
	for claim, extra := range map[string]jwt.MapClaims{
		"realm_access.roles":                {"groups": nil, "realm_access": map[string]any{"roles": []string{"admins", "devs"}}},
		"urn:zitadel:iam:org:project:roles": {"groups": nil, "urn:zitadel:iam:org:project:roles": map[string]any{"devs": map[string]any{"o1": "x"}, "admins": map[string]any{"o1": "x"}}},
		"https://app.example/groups":        {"groups": nil, "https://app.example/groups": []string{"admins", "devs"}},
	} {
		p := newIdP(t)
		p.extra = extra
		prov := p.provider()
		prov.Name, prov.GroupsClaim = "keycloak", claim
		s := newSite(t, Options{Providers: []Provider{prov}})
		code, got := read(t)(browserFor(t).Get(s.URL + "/auth/login?provider=keycloak&next=/keys"))
		if code != 200 || got != "ana@example.com admins,devs pwd,mfa /keys" {
			t.Errorf("%s: %d %q", claim, code, got)
		}
	}
}

func TestEveryNamedOIDCSetIsAProviderAndTheUnnamedOneComesFirst(t *testing.T) {
	sf := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(sf, []byte("s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"SCORIX_WEB_OIDC_ISSUER":                    "https://id.example",
		"SCORIX_WEB_OIDC_CLIENT_ID":                 "web",
		"SCORIX_WEB_OIDC_GOOGLE_ISSUER":             "https://accounts.google.com",
		"SCORIX_WEB_OIDC_GOOGLE_CLIENT_ID":          "g",
		"SCORIX_WEB_OIDC_GOOGLE_CLIENT_SECRET_FILE": sf,
		"SCORIX_WEB_OIDC_GOOGLE_LABEL":              "Google",
		"SCORIX_WEB_OIDC_AZURE_ISSUER":              "https://login.microsoftonline.com/x/v2.0",
		"SCORIX_WEB_OIDC_AZURE_CLIENT_ID":           "a",
	}
	var environ []string
	for k, v := range env {
		environ = append(environ, k+"="+v)
	}
	got, err := ProvidersFromEnv(func(k string) string { return env[k] }, environ)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].Name != "" || got[1].Name != "azure" || got[2].Name != "google" || got[2].ClientSecret != "s3cret" || got[2].Label != "Google" {
		t.Fatalf("%+v", got)
	}
	env["SCORIX_WEB_OIDC_GOOGLE_CLIENT_SECRET_FILE"] = filepath.Join(t.TempDir(), "none")
	if _, err := ProvidersFromEnv(func(k string) string { return env[k] }, environ); err == nil {
		t.Error("a missing secret file was taken")
	}
	if _, err := New(Options{Sessions: identity.NewSessions(memory.NewSessions()), Providers: []Provider{{Name: "azure", Issuer: "https://x"}}}); err == nil {
		t.Error("a provider without a client id was taken")
	}
}

func TestEachProviderHasItsButtonNextToThePasswordForm(t *testing.T) {
	a, g := newIdP(t), newIdP(t)
	pa, pg := a.provider(), g.provider()
	pa.Name, pg.Name, pg.Label = "azure", "google", "Google"
	s := newSite(t, Options{Local: true, Providers: []Provider{pa, pg}})
	code, page := read(t)(browserFor(t).Get(s.URL + "/auth/login?next=/keys"))
	for _, want := range []string{`name="password"`, `href="/auth/login?next=%2Fkeys&amp;provider=azure"`, "Continue with Google"} {
		if code != 200 || !strings.Contains(page, want) {
			t.Errorf("the login page lacks %s:\n%s", want, page)
		}
	}
	b := browserFor(t)
	b.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := b.Get(s.URL + "/auth/login?provider=google")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if loc, _ := url.Parse(res.Header.Get("Location")); loc == nil || loc.Host != mustHost(g.URL) {
		t.Fatalf("the google button went to %s", res.Header.Get("Location"))
	}
}

func mustHost(raw string) string {
	u, _ := url.Parse(raw)
	return u.Host
}

func TestABackChannelLogoutEndsOnlyTheSessionsOfItsOwnIssuer(t *testing.T) {
	a, g := newIdP(t), newIdP(t)
	pa, pg := a.provider(), g.provider()
	pa.Name, pg.Name = "azure", "google"
	s := newSite(t, Options{Local: true, Providers: []Provider{pa, pg}})
	viaA, viaG := browserFor(t), browserFor(t)
	read(t)(viaA.Get(s.URL + "/auth/login?provider=azure"))
	read(t)(viaG.Get(s.URL + "/auth/login?provider=google"))
	res, err := http.PostForm(s.URL+"/auth/backchannel-logout", url.Values{"logout_token": {a.logoutToken(t, "", nil)}})
	if code, _ := body(t, res, err); code != 200 {
		t.Fatalf("logout: %d", code)
	}
	if code, _ := read(t)(viaA.Get(s.URL + "/")); code != http.StatusUnauthorized {
		t.Fatal("the session of the issuer that logged out lived on")
	}
	if code, _ := read(t)(viaG.Get(s.URL + "/")); code != 200 {
		t.Fatal("a logout from one issuer ended a session another issuer signed in with the same sub")
	}
}

func TestAStepUpGoesBackToTheProviderThatIssuedTheSession(t *testing.T) {
	a, g := newIdP(t), newIdP(t)
	pa, pg := a.provider(), g.provider()
	pa.Name, pg.Name = "azure", "google"
	s := newSite(t, Options{Local: true, Providers: []Provider{pa, pg}})
	b := browserFor(t)
	if code, _ := read(t)(b.Get(s.URL + "/auth/login?provider=google")); code != 200 {
		t.Fatalf("sign-in at google: %d", code)
	}
	site := mustHost(s.URL)
	b.CheckRedirect = func(req *http.Request, _ []*http.Request) error {
		if req.URL.Host != site {
			return http.ErrUseLastResponse
		}
		return nil
	}
	res, err := b.Get(s.URL + "/auth/confirm?next=/keys")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	loc, _ := url.Parse(res.Header.Get("Location"))
	if loc == nil || loc.Host != mustHost(g.URL) || loc.Query().Get("max_age") != "0" {
		t.Fatalf("the step-up went to %s, want google with max_age=0", res.Header.Get("Location"))
	}
}
