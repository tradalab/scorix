package web

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/golang-jwt/jwt/v5"

	"github.com/tradalab/scorix/auth/identity"
)

func (p *idp) logoutToken(t *testing.T, typ string, extra jwt.MapClaims) string {
	t.Helper()
	c := jwt.MapClaims{"aud": "web", "events": map[string]any{backchannelURI: map[string]any{}}, "jti": "jti-" + t.Name()}
	for k, v := range extra {
		c[k] = v
	}
	raw := p.sign(t, c)
	parsed, _, err := jwt.NewParser().ParseUnverified(raw, jwt.MapClaims{})
	if err != nil {
		t.Fatal(err)
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodES256, parsed.Claims)
	tok.Header["kid"], tok.Header["typ"] = "k", typ
	if typ == "" {
		delete(tok.Header, "typ")
	}
	out, err := tok.SignedString(p.key)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func backchannelLogout(t *testing.T, s *site, tok string) int {
	t.Helper()
	res, err := http.PostForm(s.URL+"/auth/backchannel-logout", url.Values{"logout_token": {tok}})
	code, _ := body(t, res, err)
	return code
}

func signedInSession(t *testing.T, s *site) *http.Client {
	t.Helper()
	b := browserFor(t)
	if code, _ := read(t)(b.Get(s.URL + "/auth/login")); code != 200 {
		t.Fatalf("sign-in: %d", code)
	}
	return b
}

func stillSignedIn(t *testing.T, s *site, b *http.Client) bool {
	t.Helper()
	code, _ := read(t)(b.Get(s.URL + "/"))
	return code == 200
}

func TestALogoutTokenTypedAsAnotherKindOfJWTIsRefused(t *testing.T) {
	p := newIdP(t)
	s := oidcSite(t, p)
	b := signedInSession(t, s)
	for _, typ := range []string{"at+jwt", "secevent+jwt"} {
		if code := backchannelLogout(t, s, p.logoutToken(t, typ, jwt.MapClaims{"jti": typ})); code != http.StatusBadRequest {
			t.Fatalf("typ %s: %d", typ, code)
		}
	}
	if code := backchannelLogout(t, s, p.logoutToken(t, "JWT", jwt.MapClaims{"events": nil})); code != http.StatusBadRequest {
		t.Fatalf("an id_token sent as a logout token: %d", code)
	}
	if !stillSignedIn(t, s, b) {
		t.Fatal("a mistyped logout token ended the session")
	}
	if code := backchannelLogout(t, s, p.logoutToken(t, "logout+jwt", nil)); code != 200 {
		t.Fatalf("typ logout+jwt: %d", code)
	}
	if stillSignedIn(t, s, b) {
		t.Fatal("the session outlived a logout+jwt token")
	}
}

func TestALogoutTokenTypedJWTAsZitadelSendsItEndsTheSession(t *testing.T) {
	p := newIdP(t)
	s := oidcSite(t, p)
	b := signedInSession(t, s)
	if code := backchannelLogout(t, s, p.logoutToken(t, "JWT", nil)); code != 200 {
		t.Fatalf("typ JWT: %d", code)
	}
	if stillSignedIn(t, s, b) {
		t.Fatal("the session outlived the provider's logout token")
	}
}

func TestALogoutTokenWithoutIatIsRefused(t *testing.T) {
	p := newIdP(t)
	s := oidcSite(t, p)
	b := signedInSession(t, s)
	if code := backchannelLogout(t, s, p.logoutToken(t, "", jwt.MapClaims{"iat": nil})); code != http.StatusBadRequest {
		t.Fatalf("no iat: %d", code)
	}
	if code := backchannelLogout(t, s, p.logoutToken(t, "", jwt.MapClaims{"jti": nil})); code != http.StatusBadRequest {
		t.Fatalf("no jti: %d", code)
	}
	if !stillSignedIn(t, s, b) {
		t.Fatal("a refused logout token ended the session")
	}
}

func TestALogoutTokenPlayedTwiceIsRefused(t *testing.T) {
	p := newIdP(t)
	s := oidcSite(t, p)
	tok := p.logoutToken(t, "", nil)
	if code := backchannelLogout(t, s, tok); code != 200 {
		t.Fatalf("first: %d", code)
	}
	if code := backchannelLogout(t, s, tok); code != http.StatusBadRequest {
		t.Fatalf("replayed: %d", code)
	}
}

func TestALogoutTokenNamingOnlyASidEndsThatSessionAlone(t *testing.T) {
	p := newIdP(t)
	s := oidcSite(t, p)
	p.mu.Lock()
	p.extra = jwt.MapClaims{"sid": "op-1"}
	p.mu.Unlock()
	first := signedInSession(t, s)
	p.mu.Lock()
	p.extra = jwt.MapClaims{"sid": "op-2"}
	p.mu.Unlock()
	second := signedInSession(t, s)
	if code := backchannelLogout(t, s, p.logoutToken(t, "", jwt.MapClaims{"sub": nil, "sid": "op-1"})); code != 200 {
		t.Fatalf("sid-only logout: %d", code)
	}
	if stillSignedIn(t, s, first) {
		t.Fatal("the session of the logged-out sid lived on")
	}
	if !stillSignedIn(t, s, second) {
		t.Fatal("a sid-only logout ended another OP session")
	}
	if code := backchannelLogout(t, s, p.logoutToken(t, "", jwt.MapClaims{"sub": nil, "jti": "neither"})); code != http.StatusBadRequest {
		t.Fatalf("a token naming neither sub nor sid: %d", code)
	}
}

func TestALogoutTokenWhoseSidMatchesNoneEndsTheSubsSessionsThatKeptNoSid(t *testing.T) {
	p := newIdP(t)
	s := oidcSite(t, p)
	bare := signedInSession(t, s)
	p.mu.Lock()
	p.extra = jwt.MapClaims{"sid": "op-2"}
	p.mu.Unlock()
	other := signedInSession(t, s)
	if code := backchannelLogout(t, s, p.logoutToken(t, "", jwt.MapClaims{"sid": "op-1"})); code != 200 {
		t.Fatalf("sub and sid logout: %d", code)
	}
	if stillSignedIn(t, s, bare) {
		t.Fatal("a session opened from an ID token without a sid outlived a logout of its sub")
	}
	if !stillSignedIn(t, s, other) {
		t.Fatal("a logout whose sid matched none ended a session of another sid")
	}
}

func TestALogoutTokenNamingASubAndASidEndsOnlyThatSession(t *testing.T) {
	p := newIdP(t)
	s := oidcSite(t, p)
	p.mu.Lock()
	p.extra = jwt.MapClaims{"sid": "op-1"}
	p.mu.Unlock()
	first := signedInSession(t, s)
	p.mu.Lock()
	p.extra = jwt.MapClaims{"sid": "op-2"}
	p.mu.Unlock()
	second := signedInSession(t, s)
	if code := backchannelLogout(t, s, p.logoutToken(t, "", jwt.MapClaims{"sid": "op-1"})); code != 200 {
		t.Fatalf("sub and sid logout: %d", code)
	}
	if stillSignedIn(t, s, first) {
		t.Fatal("the session of the logged-out sid lived on")
	}
	if !stillSignedIn(t, s, second) {
		t.Fatal("a logout naming a sid ended every session of its sub")
	}
}

type flakySessions struct {
	identity.SessionStore
	fail atomic.Bool
}

func (f *flakySessions) DeleteByOIDCSubject(ctx context.Context, sub string) (int, error) {
	if f.fail.Load() {
		return 0, errors.New("the session store went away")
	}
	return f.SessionStore.DeleteByOIDCSubject(ctx, sub)
}

func TestALogoutTokenWhoseSessionsCouldNotEndIsTakenOnRetry(t *testing.T) {
	p := newIdP(t)
	s := oidcSite(t, p)
	flaky := &flakySessions{SessionStore: s.sessions.Store}
	s.sessions.Store = flaky
	b := signedInSession(t, s)
	tok := p.logoutToken(t, "", nil)
	flaky.fail.Store(true)
	if code := backchannelLogout(t, s, tok); code != http.StatusInternalServerError {
		t.Fatalf("with the session store down: %d", code)
	}
	flaky.fail.Store(false)
	if code := backchannelLogout(t, s, tok); code != 200 {
		t.Fatalf("the IdP's retry: %d", code)
	}
	if stillSignedIn(t, s, b) {
		t.Fatal("the session outlived the retried logout")
	}
	if code := backchannelLogout(t, s, tok); code != http.StatusBadRequest {
		t.Fatalf("replayed after it was taken: %d", code)
	}
}
