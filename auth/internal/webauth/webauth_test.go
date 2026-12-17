package webauth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/memory"
	"github.com/tradalab/scorix/auth/internal/web"
	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
)

type access struct {
	*httptest.Server
	key *ecdsa.PrivateKey
}

func cloudflare(t *testing.T) *access {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	a := &access{key: k}
	b64 := base64.RawURLEncoding.EncodeToString
	a.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/cdn-cgi/access/certs" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{"kty": "EC", "kid": "k1", "crv": "P-256", "x": b64(k.X.FillBytes(make([]byte, 32))), "y": b64(k.Y.FillBytes(make([]byte, 32)))}}})
	}))
	t.Cleanup(a.Close)
	return a
}

func (a *access) sign(t *testing.T, key *ecdsa.PrivateKey, extra jwt.MapClaims) string {
	t.Helper()
	c := jwt.MapClaims{"iss": a.URL, "aud": []string{"app-aud"}, "email": "ana@example.com", "sub": "s1", "exp": time.Now().Add(time.Hour).Unix(), "amr": []string{"pwd", "mfa"}}
	for k, v := range extra {
		if v == nil {
			delete(c, k)
		} else {
			c[k] = v
		}
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodES256, c)
	tok.Header["kid"] = "k1"
	s, err := tok.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func assertion(raw string) kernel.Call {
	return kernel.Call{Header: http.Header{"Cf-Access-Jwt-Assertion": {raw}}}
}

func TestCloudflareAccessNamesTheCallerByEmailFromAVerifiedAssertion(t *testing.T) {
	cf := cloudflare(t)
	auth, err := NewProxy(Proxy{Preset: "cloudflare-access", Issuer: cf.URL, Audience: "app-aud", Client: cf.Client()})
	if err != nil {
		t.Fatal(err)
	}
	ctx, err := auth.Authenticate(context.Background(), assertion(cf.sign(t, cf.key, nil)))
	if err != nil {
		t.Fatal(err)
	}
	p, _ := kernel.PrincipalFrom(ctx)
	info, _ := kernel.AuthInfoFrom(ctx)
	if p != (kernel.Principal{Kind: kernel.User, ID: "ana@example.com"}) || !info.Satisfies("mfa") {
		t.Fatalf("principal %+v info %+v", p, info)
	}
}

func TestAProxyAssertionThatDoesNotHoldIsRefused(t *testing.T) {
	cf := cloudflare(t)
	auth, err := NewProxy(Proxy{Preset: "cloudflare-access", Issuer: cf.URL, Audience: "app-aud", Client: cf.Client()})
	if err != nil {
		t.Fatal(err)
	}
	other, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	none, _ := jwt.NewWithClaims(jwt.SigningMethodNone, jwt.MapClaims{"iss": cf.URL, "aud": "app-aud", "email": "x@y", "exp": time.Now().Add(time.Hour).Unix()}).SignedString(jwt.UnsafeAllowNoneSignatureType)
	for name, raw := range map[string]string{
		"another app":    cf.sign(t, cf.key, jwt.MapClaims{"aud": []string{"other-aud"}}),
		"expired":        cf.sign(t, cf.key, jwt.MapClaims{"exp": time.Now().Add(-time.Hour).Unix()}),
		"another issuer": cf.sign(t, cf.key, jwt.MapClaims{"iss": "https://evil.example"}),
		"forged":         cf.sign(t, other, nil),
		"alg none":       none,
		"no email":       cf.sign(t, cf.key, jwt.MapClaims{"email": nil}),
		"not a jwt":      "hello",
	} {
		if _, err := auth.Authenticate(context.Background(), assertion(raw)); err == nil || errors.Is(err, kernel.ErrNotMine) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if _, err := auth.Authenticate(context.Background(), kernel.Call{Header: http.Header{}}); !errors.Is(err, kernel.ErrNotMine) {
		t.Errorf("no header: %v", err)
	}
}

func TestAProxyWithoutAnIssuerAudienceOrHeaderIsRefusedAtStart(t *testing.T) {
	for name, c := range map[string]struct {
		p    Proxy
		want string
	}{
		"preset":   {Proxy{Preset: "nginx", Issuer: "i", Audience: "a"}, "not one of"},
		"issuer":   {Proxy{Preset: "pomerium", Audience: "a"}, "issuer"},
		"audience": {Proxy{Preset: "cloudflare-access", Issuer: "https://t.cloudflareaccess.com"}, "audience"},
		"header":   {Proxy{Preset: "custom", Issuer: "i", Audience: "a"}, "header"},
	} {
		if _, err := NewProxy(c.p); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	p, err := Proxy{Preset: "pomerium", Issuer: "verify.example.com", Audience: "a"}.resolved()
	if err != nil || p.JWKSURL != "https://verify.example.com/.well-known/pomerium/jwks.json" || p.Header != "X-Pomerium-Jwt-Assertion" {
		t.Fatalf("%+v %v", p, err)
	}
}

func TestAnUnsignedHeaderCountsOnlyFromATrustedProxy(t *testing.T) {
	auth := TrustedHeader("Tailscale-User-Login", []netip.Prefix{netip.MustParsePrefix("100.64.0.0/10")})
	call := func(peer, user string) kernel.Call {
		h := http.Header{}
		if user != "" {
			h.Set("Tailscale-User-Login", user)
		}
		return kernel.Call{Header: h, Peer: peer}
	}
	ctx, err := auth.Authenticate(context.Background(), call("[::ffff:100.100.1.2]:5000", "ana@example.com"))
	if p, _ := kernel.PrincipalFrom(ctx); err != nil || p.ID != "ana@example.com" {
		t.Fatalf("trusted: %v %+v", err, p)
	}
	if _, err := auth.Authenticate(context.Background(), call("203.0.113.9:5000", "ana@example.com")); fault.CodeOf(err) != fault.CodeUnauthenticated {
		t.Errorf("from the internet: %v", err)
	}
	if _, err := auth.Authenticate(context.Background(), call("100.100.1.2:5000", "")); !errors.Is(err, kernel.ErrNotMine) {
		t.Errorf("no header: %v", err)
	}
}

func TestFromEnvRefusesWhatItCannotUse(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"cidr":  {"SCORIX_WEB_TRUSTED_PROXIES": "tailnet", "SCORIX_WEB_TRUSTED_HEADER": "X-User"},
		"proxy": {"SCORIX_WEB_PROXY_PRESET": "cloudflare-access"},
	} {
		if _, err := FromEnv(func(k string) string { return env[k] }); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if got, err := FromEnv(func(string) string { return "" }); err != nil || len(got) != 0 {
		t.Fatalf("nothing set: %v %v", got, err)
	}
}

type clock struct{ now time.Time }

func (c *clock) at() time.Time { return c.now }

func newSessions() *identity.Sessions {
	return identity.NewSessions(memory.NewSessions())
}

func sessions() (*identity.Sessions, *clock) {
	c := &clock{now: time.Unix(1_700_000_000, 0)}
	s := newSessions()
	s.Idle, s.Absolute, s.Now = 8*time.Hour, 7*24*time.Hour, c.at
	return s, c
}

func start(t *testing.T, s *identity.Sessions, from identity.Session) string {
	t.Helper()
	id, err := s.Start(context.Background(), from)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func live(s *identity.Sessions, id string) bool {
	_, err := s.Get(context.Background(), id)
	return err == nil
}

func withCookie(id string) kernel.Call {
	return kernel.Call{Header: http.Header{"Cookie": {web.NewCookies("scorix").Session(true) + "=" + id}}, Secure: true}
}

func TestASessionEndsWhenIdleOrOldButNotWhileUsed(t *testing.T) {
	s, c := sessions()
	ana := kernel.Principal{Kind: kernel.User, ID: "ana"}
	id := start(t, s, identity.Session{Principal: ana, Info: kernel.AuthInfo{Acr: "mfa"}})
	for range 30 {
		c.now = c.now.Add(7 * time.Hour)
		if !live(s, id) && c.now.Sub(time.Unix(1_700_000_000, 0)) < s.Absolute {
			t.Fatalf("a session in use ended at %v", c.now)
		}
	}
	if live(s, id) {
		t.Fatal("a session outlived its absolute limit")
	}
	idle := start(t, s, identity.Session{Principal: ana})
	c.now = c.now.Add(s.Idle + time.Second)
	if _, err := s.Authenticator(web.NewCookies("scorix").FromCall).Authenticate(context.Background(), withCookie(idle)); fault.CodeOf(err) != fault.CodeUnauthenticated {
		t.Fatalf("idle: %v", err)
	}
}

func TestOnlyTheOwnerEndsASessionAndItsWatchersHear(t *testing.T) {
	s, _ := sessions()
	ana, bo := kernel.Principal{Kind: kernel.User, ID: "ana"}, kernel.Principal{Kind: kernel.User, ID: "bo"}
	id := start(t, s, identity.Session{Principal: ana})
	ctx, err := s.Authenticator(web.NewCookies("scorix").FromCall).Authenticate(context.Background(), withCookie(id))
	if err != nil {
		t.Fatal(err)
	}
	info, _ := kernel.AuthInfoFrom(ctx)
	if info.Session == "" || strings.Contains(id, info.Session) {
		t.Fatalf("handle %q must name the session without being its secret", info.Session)
	}
	ended, stop := s.Watch(identity.IDOf(id))
	defer stop()
	if ok, _ := s.End(context.Background(), bo, info.Session); ok {
		t.Fatal("bo ended ana's session")
	}
	anas, _ := s.Of(context.Background(), ana)
	bos, _ := s.Of(context.Background(), bo)
	if len(anas) != 1 || len(bos) != 0 {
		t.Fatal("sessions listed under the wrong person")
	}
	if ok, err := s.End(context.Background(), ana, info.Session); !ok || err != nil {
		t.Fatalf("ana could not end her session: %v", err)
	}
	select {
	case <-ended:
	default:
		t.Fatal("a watcher was not told the session ended")
	}
	if _, err := s.Authenticator(web.NewCookies("scorix").FromCall).Authenticate(context.Background(), withCookie(id)); err == nil {
		t.Fatal("an ended session still signs in")
	}
	if _, err := s.Authenticator(web.NewCookies("scorix").FromCall).Authenticate(context.Background(), kernel.Call{Header: http.Header{}}); !errors.Is(err, kernel.ErrNotMine) {
		t.Fatalf("no cookie: %v", err)
	}
}

func claimRolesOf(t *testing.T, spec, claim string) func(context.Context) []string {
	t.Helper()
	byGroup, err := ParseClaimRoles(spec)
	if err != nil {
		t.Fatal(err)
	}
	m, err := NewMapping(byGroup, nil)
	if err != nil {
		t.Fatal(err)
	}
	return func(ctx context.Context) []string { return ClaimRoles(ctx, m, claim) }
}

func TestRolesComeFromTheAssertionsGroupsAndTheStarRole(t *testing.T) {
	cf := cloudflare(t)
	auth, _ := NewProxy(Proxy{Preset: "cloudflare-access", Issuer: cf.URL, Audience: "app-aud", Client: cf.Client()})
	roles := claimRolesOf(t, "admins:admin, devs:editor, devs:viewer, *:viewer", "")
	ctx, err := auth.Authenticate(context.Background(), assertion(cf.sign(t, cf.key, jwt.MapClaims{"groups": []string{"devs"}})))
	if err != nil {
		t.Fatal(err)
	}
	if got := roles(ctx); !slices.Equal(got, []string{"editor", "viewer"}) {
		t.Errorf("devs hold %v, want editor and viewer once", got)
	}
	if got := roles(context.Background()); !slices.Equal(got, []string{"viewer"}) {
		t.Errorf("a caller with no groups holds %v, want the star role", got)
	}
	if _, err := ParseClaimRoles("admins"); err == nil {
		t.Error("a pair with no role was accepted")
	}
}

func TestAWireGuardPeerIsNamedByItsTunnelAddress(t *testing.T) {
	peers, err := ParsePeers("10.8.0.0/24=team:readers, 10.8.0.2=ana:admins+devs, fd00::5=bo")
	if err != nil {
		t.Fatal(err)
	}
	auth := Peers(peers)
	roles := claimRolesOf(t, "admins:admin,readers:read", "")
	from := func(peer string, xff ...string) kernel.Call {
		h := http.Header{}
		for _, x := range xff {
			h.Add("X-Forwarded-For", x)
		}
		return kernel.Call{Header: h, Peer: peer}
	}
	for name, c := range map[string]struct {
		call kernel.Call
		who  string
		role string
	}{
		"exact host wins over its range": {from("10.8.0.2:51820"), "ana", "admin"},
		"rest of the range":              {from("10.8.0.9:51820"), "team", "read"},
		"ipv6":                           {from("[fd00::5]:1"), "bo", ""},
	} {
		ctx, err := auth.Authenticate(context.Background(), c.call)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if p, _ := kernel.PrincipalFrom(ctx); p.ID != c.who {
			t.Errorf("%s: %s, want %s", name, p.ID, c.who)
		}
		if c.role != "" && !slices.Contains(roles(ctx), c.role) {
			t.Errorf("%s: lacks role %s", name, c.role)
		}
	}
	for name, call := range map[string]kernel.Call{
		"outside the tunnel":           from("203.0.113.9:443"),
		"forged hop from outside":      from("203.0.113.9:443", "10.8.0.2"),
		"ingress with no hop":          from("10.42.3.4:80"),
		"ingress naming a tunnel peer": from("10.42.3.4:80", "10.8.0.2"),
	} {
		if _, err := auth.Authenticate(context.Background(), call); !errors.Is(err, kernel.ErrNotMine) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, bad := range []string{"10.8.0.2", "nowhere=ana", "10.8.0.2="} {
		if _, err := ParsePeers(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestTheRolesClaimIsAPathAndTakesAListAStringOrAnObjectsKeys(t *testing.T) {
	cf := cloudflare(t)
	auth, _ := NewProxy(Proxy{Preset: "cloudflare-access", Issuer: cf.URL, Audience: "app-aud", Client: cf.Client()})
	for name, c := range map[string]struct {
		claim  string
		claims jwt.MapClaims
	}{
		"keycloak realm roles":  {"realm_access.roles", jwt.MapClaims{"realm_access": map[string]any{"roles": []string{"admins"}}}},
		"zitadel project roles": {"urn:zitadel:iam:org:project:roles", jwt.MapClaims{"urn:zitadel:iam:org:project:roles": map[string]any{"admins": map[string]any{"org1": "tradalab"}}}},
		"entra app roles":       {"roles", jwt.MapClaims{"roles": []string{"admins"}}},
		"a single string":       {"role", jwt.MapClaims{"role": "admins"}},
	} {
		ctx, err := auth.Authenticate(context.Background(), assertion(cf.sign(t, cf.key, c.claims)))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := claimRolesOf(t, "admins:admin", c.claim)(ctx); !slices.Contains(got, "admin") {
			t.Errorf("%s: %v", name, got)
		}
		if got := claimRolesOf(t, "admins:admin", "elsewhere.roles")(ctx); len(got) != 0 {
			t.Errorf("%s: a missing path granted %v", name, got)
		}
	}
}
