package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/memory"
	"github.com/tradalab/scorix/kernel"
)

func TestAnUnprefixedSessionCookieIsIgnoredOverHTTPS(t *testing.T) {
	c := NewCookies("scorix")
	s := identity.NewSessions(memory.NewSessions())
	secret, err := s.Start(context.Background(), identity.Session{Principal: kernel.Principal{Kind: kernel.User, ID: "ana"}})
	if err != nil {
		t.Fatal(err)
	}
	auth := s.Authenticator(c.FromCall)
	plain := http.Header{"Cookie": {"scorix_session=" + secret}}
	if _, err := auth.Authenticate(context.Background(), kernel.Call{Header: plain, Secure: true}); err == nil {
		t.Fatal("an HTTPS call signed in with the unprefixed scorix_session cookie")
	}
	if _, err := auth.Authenticate(context.Background(), kernel.Call{Header: plain}); err != nil {
		t.Fatalf("plain HTTP with scorix_session: %v", err)
	}
	host := http.Header{"Cookie": {"__Host-scorix_session=" + secret}}
	if _, err := auth.Authenticate(context.Background(), kernel.Call{Header: host, Secure: true}); err != nil {
		t.Fatalf("HTTPS with __Host-scorix_session: %v", err)
	}
	if _, err := auth.Authenticate(context.Background(), kernel.Call{Header: host}); err == nil {
		t.Fatal("a plain HTTP call signed in with the __Host- cookie")
	}
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "127.0.0.1:5000"
	r.Header.Set("X-Forwarded-Proto", "https")
	r.Header.Set("Cookie", "scorix_session="+secret)
	if c.Of(r) != "" {
		t.Fatal("Of read the unprefixed cookie of an HTTPS request")
	}
}

func TestClearingTheSessionForgetsBothCookieNames(t *testing.T) {
	for _, proto := range []string{"http", "https"} {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = "127.0.0.1:5000"
		r.Header.Set("X-Forwarded-Proto", proto)
		w := httptest.NewRecorder()
		NewCookies("scorix").Clear(w, r)
		var cleared []string
		for _, ck := range w.Result().Cookies() {
			if ck.MaxAge < 0 {
				cleared = append(cleared, ck.Name)
			}
		}
		slices.Sort(cleared)
		if !slices.Equal(cleared, []string{"__Host-scorix_session", "scorix_session"}) {
			t.Fatalf("%s: cleared %v", proto, cleared)
		}
	}
}

func TestAuxiliaryCookiesTakeACookiePrefixOverHTTPS(t *testing.T) {
	s := newSite(t, Options{Local: true})
	for _, tc := range []struct {
		proto, want string
	}{{"http", "scorix_csrf"}, {"https", "__Secure-scorix_csrf"}} {
		r := httptest.NewRequest("GET", s.URL+"/auth/login", nil)
		r.RemoteAddr = "127.0.0.1:5000"
		r.Header.Set("X-Forwarded-Proto", tc.proto)
		w := httptest.NewRecorder()
		s.srv.loginPage(w, r)
		var names []string
		for _, ck := range w.Result().Cookies() {
			names = append(names, ck.Name)
			if ck.Name == tc.want && (ck.Path != "/auth/" || ck.Secure != (tc.proto == "https")) {
				t.Errorf("%s: %s has Path %q Secure %v", tc.proto, ck.Name, ck.Path, ck.Secure)
			}
		}
		if !slices.Contains(names, tc.want) {
			t.Fatalf("%s: the login page set %v, want %s", tc.proto, names, tc.want)
		}
		if got := w.Result().Header.Get("Cross-Origin-Opener-Policy"); got != "same-origin" {
			t.Errorf("%s: Cross-Origin-Opener-Policy is %q", tc.proto, got)
		}
	}
	c := NewCookies("scorix")
	for kind, want := range map[string]string{csrfCookie: "__Host-scorix_csrf", loginCookie: "__Host-scorix_login", pendingCookie: "__Host-scorix_pending", magicCookie: "__Host-scorix_magic", passkeyCookie: "__Host-scorix_passkey"} {
		if got := c.aux(kind, "/", true); got != want {
			t.Errorf("at Path=/ %s is %q, want %q", kind, got, want)
		}
	}
}
