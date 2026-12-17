package webauth

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/kernel"
)

func TestEnvNeedsCIDRsForATrustedHeader(t *testing.T) {
	if _, err := FromEnv(func(k string) string { return map[string]string{"SCORIX_WEB_TRUSTED_HEADER": "X-User"}[k] }); err == nil {
		t.Error("a trusted header with no trusted addresses was taken")
	}
	both := map[string]string{"SCORIX_WEB_TRUSTED_HEADER": "X-User", "SCORIX_WEB_TRUSTED_PROXIES": "10.0.0.0/8"}
	if got, err := FromEnv(func(k string) string { return both[k] }); err != nil || len(got) != 1 {
		t.Errorf("header with proxies: %v %v", got, err)
	}
	peerIsAProxy := map[string]string{"SCORIX_WEB_PEERS": "10.42.0.2=ana", "SCORIX_TRUSTED_PROXIES": "10.42.0.0/16"}
	if _, err := FromEnv(func(k string) string { return peerIsAProxy[k] }); err == nil {
		t.Error("a peer inside a trusted proxy range was taken, so everyone behind that proxy would be ana")
	}
	peerBesideAProxy := map[string]string{"SCORIX_WEB_PEERS": "10.8.0.2=ana", "SCORIX_TRUSTED_PROXIES": "10.42.0.0/16"}
	if got, err := FromEnv(func(k string) string { return peerBesideAProxy[k] }); err != nil || len(got) != 1 {
		t.Errorf("a peer outside the proxies: %v %v", got, err)
	}
}

func TestEndSubjectEndsOnlyThatPersonsSessions(t *testing.T) {
	s := newSessions()
	ana := start(t, s, identity.Session{Principal: kernel.Principal{Kind: kernel.User, ID: "ana"}, Subject: "sub-ana"})
	bo := start(t, s, identity.Session{Principal: kernel.Principal{Kind: kernel.User, ID: "bo"}, Subject: "sub-bo"})
	local := start(t, s, identity.Session{Principal: kernel.Principal{Kind: kernel.User, ID: "cy"}})
	if n, err := s.EndOIDCSubject(context.Background(), "sub-ana"); n != 1 || err != nil {
		t.Fatalf("ended %d: %v", n, err)
	}
	if n, _ := s.EndOIDCSubject(context.Background(), ""); n != 0 {
		t.Fatal("an empty subject ended sessions with no subject")
	}
	for id, want := range map[string]bool{ana: false, bo: true, local: true} {
		if ok := live(s, id); ok != want {
			t.Errorf("%s live = %v", id, ok)
		}
	}
}

func TestTheListOfSessionsLeavesOutOneThatOutlivedItsAbsoluteLimit(t *testing.T) {
	s, c := sessions()
	ana := kernel.Principal{Kind: kernel.User, ID: "ana"}
	id := identity.IDOf(start(t, s, identity.Session{Principal: ana}))
	for c.now.Sub(time.Unix(1_700_000_000, 0)) <= s.Absolute {
		c.now = c.now.Add(time.Hour)
		if err := s.Store.Touch(context.Background(), id, c.now); err != nil {
			t.Fatal(err)
		}
	}
	if got, _ := s.Of(context.Background(), ana); len(got) != 0 {
		t.Fatalf("a session past its absolute limit is listed: %d", len(got))
	}
}

func TestRolesRefuseAPairWithNoGroupOrRole(t *testing.T) {
	for _, spec := range []string{"admins", ":admin", "admins:", "admins:admin,,"} {
		if _, err := ParseClaimRoles(spec); err == nil {
			t.Errorf("%q was taken", spec)
		}
	}
}

func TestAProxyAssertionMayComeAsABearerToken(t *testing.T) {
	a := cloudflare(t)
	auth, err := NewProxy(Proxy{Preset: "custom", Issuer: a.URL, Audience: "app-aud", Header: "Authorization", JWKSURL: a.URL + "/cdn-cgi/access/certs", UserClaim: "email"})
	if err != nil {
		t.Fatal(err)
	}
	tok := a.sign(t, a.key, nil)
	ctx, err := auth.Authenticate(context.Background(), kernel.Call{Header: http.Header{"Authorization": {"Bearer " + tok}}})
	if err != nil {
		t.Fatal(err)
	}
	if p, _ := kernel.PrincipalFrom(ctx); p.ID == "" {
		t.Fatal("no principal")
	}
	if _, err := auth.Authenticate(context.Background(), kernel.Call{Header: http.Header{"Authorization": {"Basic " + tok}}}); err == nil || errors.Is(err, kernel.ErrNotMine) {
		t.Fatalf("a Basic scheme passed as an assertion: %v", err)
	}
}
