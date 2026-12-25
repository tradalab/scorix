package account

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/module/moduletest"
	"github.com/tradalab/scorix/oauth"
	"github.com/tradalab/scorix/secrets"
)

type idp struct {
	*httptest.Server
	key       *ecdsa.PrivateKey
	mu        sync.Mutex
	codes     map[string]grant
	live      map[string]bool
	access    map[string]bool
	issued    []string
	revoked   []string
	rotate    bool
	serial    int
	noIDToken bool
}

type grant struct{ challenge, nonce, redirect string }

func newIDP(t *testing.T) *idp {
	t.Helper()
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	p := &idp{key: k, codes: map[string]grant{}, live: map[string]bool{}, access: map[string]bool{}, rotate: true}
	b64 := base64.RawURLEncoding.EncodeToString
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(oauth.Provider{Issuer: p.URL, AuthURL: p.URL + "/authorize", TokenURL: p.URL + "/token", DeviceURL: p.URL + "/device", RevocationURL: p.URL + "/revoke", JWKSURL: p.URL + "/keys", UserInfoURL: p.URL + "/userinfo"})
		case "/keys":
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{"kty": "EC", "kid": "k", "crv": "P-256", "x": b64(k.X.FillBytes(make([]byte, 32))), "y": b64(k.Y.FillBytes(make([]byte, 32)))}}})
		case "/authorize":
			q := r.URL.Query()
			code := "c" + q.Get("state")[:8]
			p.codes[code] = grant{q.Get("code_challenge"), q.Get("nonce"), q.Get("redirect_uri")}
			http.Redirect(w, r, q.Get("redirect_uri")+"?code="+code+"&state="+url.QueryEscape(q.Get("state")), http.StatusFound)
		case "/device":
			_ = json.NewEncoder(w).Encode(map[string]any{"device_code": "dev", "user_code": "WDJB-MJHT", "verification_uri": p.URL + "/activate", "interval": 1, "expires_in": 60})
		case "/token":
			w.Header().Set("Content-Type", "application/json")
			_ = r.ParseForm()
			switch r.Form.Get("grant_type") {
			case "authorization_code":
				g, ok := p.codes[r.Form.Get("code")]
				delete(p.codes, r.Form.Get("code"))
				sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
				if !ok || b64(sum[:]) != g.challenge {
					w.WriteHeader(400)
					_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
					return
				}
				p.issue(t, w, g.nonce, "")
			case "urn:ietf:params:oauth:grant-type:device_code":
				p.issue(t, w, "", "")
			case "refresh_token":
				old := r.Form.Get("refresh_token")
				if !p.live[old] {
					w.WriteHeader(400)
					_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
					return
				}
				if !p.rotate {
					p.issue(t, w, "", old)
					return
				}
				delete(p.live, old)
				p.issue(t, w, "", "")
			}
		case "/userinfo":
			if !p.access[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")] {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"sub": "ana", "name": "Ana"})
		case "/revoke":
			_ = r.ParseForm()
			p.revoked = append(p.revoked, r.Form.Get("token"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(p.Close)
	return p
}

func (p *idp) issue(t *testing.T, w http.ResponseWriter, nonce, keep string) {
	p.serial++
	claims := jwt.MapClaims{"iss": p.URL, "aud": "app", "sub": "ana", "iat": time.Now().Unix(), "name": "Ana", "email": "ana@example.com", "exp": time.Now().Add(time.Hour).Unix()}
	if nonce != "" {
		claims["nonce"] = nonce
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodES256, claims)
	tok.Header["kid"] = "k"
	id, err := tok.SignedString(p.key)
	if err != nil {
		t.Error(err)
	}
	refresh := keep
	if refresh == "" {
		refresh = fmt.Sprintf("refresh-%d", p.serial)
		p.live[refresh] = true
	}
	access := fmt.Sprintf("access-%d", p.serial)
	p.access[access] = true
	p.issued = append(p.issued, access, refresh)
	body := map[string]any{"access_token": access, "token_type": "Bearer", "expires_in": 300, "refresh_token": refresh}
	if !p.noIDToken {
		body["id_token"] = id
	}
	_ = json.NewEncoder(w).Encode(body)
}

func (p *idp) valid(token string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.access[token]
}

func (p *idp) expire(token string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.access, token)
}

func (p *idp) tokens() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.issued...)
}

type events struct {
	mu   sync.Mutex
	seen []string
	code oauth.DeviceCode
}

func (e *events) emit(name string, payload any) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.seen = append(e.seen, name)
	if d, ok := payload.(oauth.DeviceCode); ok {
		e.code = d
	}
}

func (e *events) count(name string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for _, s := range e.seen {
		if s == name {
			n++
		}
	}
	return n
}

func load(t *testing.T, p *idp, resources ...string) (*Module, *moduletest.Rig, *events) {
	t.Helper()
	m := New()
	m.http = p.Client()
	seal, err := secrets.NewWithKey(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	m.seal = seal
	rig := moduletest.Load(t, m, map[string]any{"issuer": p.URL, "client_id": "app", "resources": resources})
	ev := &events{}
	m.emit = ev.emit
	return m, rig, ev
}

func follow(t *testing.T) func(context.Context, string) error {
	return func(_ context.Context, u string) error {
		go func() {
			res, err := http.Get(u)
			if err != nil {
				t.Error(err)
				return
			}
			_ = res.Body.Close()
		}()
		return nil
	}
}

func assertNoToken(t *testing.T, p *idp, where string, data []byte) {
	t.Helper()
	for _, tok := range p.tokens() {
		if strings.Contains(string(data), tok) {
			t.Fatalf("%s carries token %q: %s", where, tok, data)
		}
	}
}

func TestDeviceSignInShowsTheCodeAndNoIPCAnswerCarriesAToken(t *testing.T) {
	p := newIDP(t)
	m, rig, ev := load(t, p)
	out, err := rig.Call("SignIn", map[string]any{"mode": "device"})
	if err != nil {
		t.Fatal(err)
	}
	if ev.code.UserCode != "WDJB-MJHT" || ev.count("changed") != 1 {
		t.Fatalf("events %v, code %+v", ev.seen, ev.code)
	}
	var acc Account
	if err := json.Unmarshal(out, &acc); err != nil || acc.Subject != "ana" || !acc.Active || acc.Email != "ana@example.com" {
		t.Fatalf("signed in as %s (%v)", out, err)
	}
	assertNoToken(t, p, "SignIn", out)
	for _, method := range []string{"Accounts", "UserInfo"} {
		got, err := rig.Call(method, nil)
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		assertNoToken(t, p, method, got)
	}
	disk, err := os.ReadFile(m.path)
	if err != nil {
		t.Fatal(err)
	}
	assertNoToken(t, p, "accounts.json", disk)
}

func TestBrowserSignInGoesThroughTheLoopbackRedirect(t *testing.T) {
	p := newIDP(t)
	m, rig, _ := load(t, p)
	m.open = follow(t)
	out, err := rig.Call("SignIn", map[string]any{"mode": "browser"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), `"subject":"ana"`) {
		t.Fatalf("signed in as %s", out)
	}
}

func TestAnUnknownModeOrAGrantWithoutIDTokenIsRefused(t *testing.T) {
	p := newIDP(t)
	_, rig, _ := load(t, p)
	if _, err := rig.Call("SignIn", map[string]any{"mode": "password"}); err == nil {
		t.Fatal("mode password signed in")
	}
	p.noIDToken = true
	_, err := rig.Call("SignIn", map[string]any{"mode": "device"})
	if fault.CodeOf(err) != fault.CodeUnauthenticated {
		t.Fatalf("no ID token gave %v", err)
	}
}

func TestTheTransportLendsTheTokenOnlyToResourceHostsAndRetriesA401Once(t *testing.T) {
	p := newIDP(t)
	var mu sync.Mutex
	var seen []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Get("Authorization"))
		mu.Unlock()
		body, _ := io.ReadAll(r.Body)
		if !p.valid(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write(body)
	}))
	defer api.Close()
	last := func() string {
		mu.Lock()
		defer mu.Unlock()
		return seen[len(seen)-1]
	}
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("the token went to a host outside resources")
		}
	}))
	defer other.Close()
	m, rig, _ := load(t, p, strings.TrimPrefix(api.URL, "http://"))
	if _, err := rig.Call("SignIn", map[string]any{"mode": "device"}); err != nil {
		t.Fatal(err)
	}
	c := &http.Client{Transport: m.Transport(nil)}
	post := func() *http.Response {
		res, err := c.Post(api.URL, "text/plain", strings.NewReader("hello"))
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	res := post()
	_ = res.Body.Close()
	if res.StatusCode != 200 || last() != "Bearer access-1" {
		t.Fatalf("first call %d with %q", res.StatusCode, last())
	}
	p.expire("access-1")
	res = post()
	body, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if res.StatusCode != 200 || string(body) != "hello" || last() != "Bearer access-2" {
		t.Fatalf("after expiry %d %q with %q", res.StatusCode, body, last())
	}
	if _, err := c.Get(other.URL); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodGet, api.URL, nil)
	req.Header.Set("Authorization", "Bearer mine")
	if res, err := c.Do(req); err == nil {
		_ = res.Body.Close()
	}
	if last() != "Bearer mine" {
		t.Fatalf("the caller's own Authorization was replaced: %q", last())
	}
}

func TestTheRotatedRefreshTokenIsKeptSealed(t *testing.T) {
	p := newIDP(t)
	m, rig, _ := load(t, p)
	if _, err := rig.Call("SignIn", map[string]any{"mode": "device"}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.token(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	plain, err := m.seal.DecryptString(m.saved.Accounts[0].Refresh)
	if err != nil || plain != "refresh-2" {
		t.Fatalf("kept %q (%v)", plain, err)
	}
	p.rotate = false
	if _, err := m.token(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if plain, _ = m.seal.DecryptString(m.saved.Accounts[0].Refresh); plain != "refresh-2" {
		t.Fatalf("an unrotated refresh replaced the kept one with %q", plain)
	}
}

func TestTwoProcessesSharingTheAccountsFileBothStaySignedInThroughRotation(t *testing.T) {
	p := newIDP(t)
	one, rig, _ := load(t, p)
	if _, err := rig.Call("SignIn", map[string]any{"mode": "device"}); err != nil {
		t.Fatal(err)
	}
	two, _, _ := load(t, p)
	two.path = one.path
	if err := two.load(); err != nil {
		t.Fatal(err)
	}
	for i, m := range []*Module{one, two, one, two} {
		if _, err := m.token(context.Background(), true); err != nil {
			t.Fatalf("refresh %d: %v", i, err)
		}
	}
	if err := one.SignOut(context.Background(), AccountRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := two.token(context.Background(), true); !errors.Is(err, ErrSignedOut) {
		t.Fatalf("after the other process signed out: %v", err)
	}
}

func TestARefusedRefreshTokenSignsTheAccountOut(t *testing.T) {
	p := newIDP(t)
	m, rig, ev := load(t, p)
	if _, err := rig.Call("SignIn", map[string]any{"mode": "device"}); err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	clear(p.live)
	p.mu.Unlock()
	_, err := m.token(context.Background(), true)
	if !errors.Is(err, ErrSignedOut) {
		t.Fatalf("refused refresh gave %v", err)
	}
	if len(m.saved.Accounts) != 0 || m.saved.Active != "" || ev.count("changed") != 2 {
		t.Fatalf("still signed in: %+v, events %v", m.saved, ev.seen)
	}
}

func TestSignOutRevokesTheRefreshTokenAndSwitchNeedsAKnownAccount(t *testing.T) {
	p := newIDP(t)
	m, rig, _ := load(t, p)
	if _, err := rig.Call("SignIn", map[string]any{"mode": "device"}); err != nil {
		t.Fatal(err)
	}
	if _, err := rig.Call("Switch", map[string]any{"id": "nobody"}); fault.CodeOf(err) != fault.CodeNotFound {
		t.Fatalf("switch to nobody gave %v", err)
	}
	if _, err := rig.Call("SignOut", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if len(p.revoked) != 1 || p.revoked[0] != "refresh-1" || len(m.saved.Accounts) != 0 {
		t.Fatalf("revoked %v, left %+v", p.revoked, m.saved)
	}
	if _, err := m.token(context.Background(), false); !errors.Is(err, ErrSignedOut) {
		t.Fatalf("token after sign-out gave %v", err)
	}
}

func TestAccountsSurviveARestart(t *testing.T) {
	p := newIDP(t)
	m, rig, _ := load(t, p)
	if _, err := rig.Call("SignIn", map[string]any{"mode": "device"}); err != nil {
		t.Fatal(err)
	}
	again := New()
	again.path = m.path
	if err := again.load(); err != nil {
		t.Fatal(err)
	}
	if len(again.saved.Accounts) != 1 || again.saved.Active != m.saved.Active {
		t.Fatalf("reloaded %+v", again.saved)
	}
}

func TestEveryHostAsAResourceIsRefused(t *testing.T) {
	p := newIDP(t)
	m := New()
	if _, err := moduletest.TryLoad(t, m, map[string]any{"issuer": p.URL, "client_id": "app", "resources": []string{"*"}}); err == nil {
		t.Fatal(`resources "*" loaded`)
	}
	if _, err := moduletest.TryLoad(t, New(), map[string]any{"client_id": "app"}); err == nil {
		t.Fatal("no issuer loaded")
	}
}

func TestUserInfoRefreshesOnceWhenTheIssuerRefusesTheAccessToken(t *testing.T) {
	p := newIDP(t)
	_, rig, _ := load(t, p)
	if _, err := rig.Call("SignIn", map[string]any{"mode": "device"}); err != nil {
		t.Fatal(err)
	}
	p.expire("access-1")
	out, err := rig.Call("UserInfo", nil)
	if err != nil || !strings.Contains(string(out), `"name":"Ana"`) {
		t.Fatalf("userinfo after expiry: %s (%v)", out, err)
	}
	assertNoToken(t, p, "UserInfo", out)
}

func TestFetchesThatFindTheTokenExpiredTogetherRefreshItOnceAndStaySignedIn(t *testing.T) {
	p := newIDP(t)
	m, rig, _ := load(t, p)
	if _, err := rig.Call("SignIn", map[string]any{"mode": "device"}); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	m.access[m.saved.Active].Expiry = time.Now().Add(-time.Minute)
	m.mu.Unlock()
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Go(func() {
			if _, err := m.token(context.Background(), false); err != nil {
				errs <- err
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("a fetch lost its token: %v", err)
	}
	if len(m.saved.Accounts) != 1 {
		t.Fatalf("a rotated refresh token signed the account out: %+v", m.saved)
	}
}

func TestTheTokenIsNotLentOverPlainHTTPBeyondLoopback(t *testing.T) {
	for raw, want := range map[string]bool{
		"https://api.example.test/x": true, "http://api.example.test/x": false, "http://api.example.test:8080/x": false,
		"http://127.0.0.1:8080/x": true, "http://localhost/x": true, "http://[::1]/x": true, "http://localhost.evil.test/x": false,
	} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got := private(u); got != want {
			t.Errorf("%s = %v, want %v", raw, got, want)
		}
	}
}
