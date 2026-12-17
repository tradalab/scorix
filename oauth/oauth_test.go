package oauth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

type idp struct {
	*httptest.Server
	key       *ecdsa.PrivateKey
	mu        sync.Mutex
	codes     map[string]grant
	refreshes map[string]bool
	revoked   []string
	polls     int
	approve   bool
	badNonce  bool
	resources []string
	claims    jwt.MapClaims
	issParam  string
	alwaysIss bool
}

type grant struct{ challenge, nonce, redirect string }

func newIDP(t *testing.T) *idp {
	t.Helper()
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	p := &idp{key: k, codes: map[string]grant{}, refreshes: map[string]bool{}}
	b64 := base64.RawURLEncoding.EncodeToString
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		switch r.URL.Path {
		case "/.well-known/openid-configuration", "/tenant/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(Provider{Issuer: p.URL, AuthURL: p.URL + "/authorize", TokenURL: p.URL + "/token", DeviceURL: p.URL + "/device", RevocationURL: p.URL + "/revoke", JWKSURL: p.URL + "/keys", IssParameter: p.alwaysIss})
		case "/keys":
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{"kty": "EC", "kid": "k", "crv": "P-256", "x": b64(k.X.FillBytes(make([]byte, 32))), "y": b64(k.Y.FillBytes(make([]byte, 32)))}}})
		case "/authorize":
			q := r.URL.Query()
			p.resources = append(p.resources, "authorize="+q.Get("resource"))
			if q.Get("code_challenge_method") != "S256" || q.Get("client_id") != "app" {
				http.Error(w, "bad request", 400)
				return
			}
			code := "c" + q.Get("state")[:8]
			p.codes[code] = grant{q.Get("code_challenge"), q.Get("nonce"), q.Get("redirect_uri")}
			back := q.Get("redirect_uri") + "?code=" + code + "&state=" + url.QueryEscape(q.Get("state"))
			if p.issParam != "" {
				back += "&iss=" + url.QueryEscape(p.issParam)
			}
			http.Redirect(w, r, back, http.StatusFound)
		case "/device":
			_ = r.ParseForm()
			p.resources = append(p.resources, "device="+r.Form.Get("resource"))
			_ = json.NewEncoder(w).Encode(map[string]any{"device_code": "dev", "user_code": "WDJB-MJHT", "verification_uri": p.URL + "/activate", "interval": 1, "expires_in": 60})
		case "/token":
			w.Header().Set("Content-Type", "application/json")
			_ = r.ParseForm()
			p.resources = append(p.resources, "token="+r.Form.Get("resource"))
			switch r.Form.Get("grant_type") {
			case "authorization_code":
				g, ok := p.codes[r.Form.Get("code")]
				delete(p.codes, r.Form.Get("code"))
				sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
				if !ok || b64(sum[:]) != g.challenge || r.Form.Get("redirect_uri") != g.redirect {
					w.WriteHeader(400)
					_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
					return
				}
				nonce := g.nonce
				if p.badNonce {
					nonce = "other"
				}
				p.issue(t, w, nonce)
			case "urn:ietf:params:oauth:grant-type:device_code":
				p.polls++
				if !p.approve {
					w.WriteHeader(400)
					_, _ = w.Write([]byte(`{"error":"authorization_pending"}`))
					p.approve = p.polls >= 2
					return
				}
				p.issue(t, w, "")
			case "refresh_token":
				if !p.refreshes[r.Form.Get("refresh_token")] {
					w.WriteHeader(400)
					_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
					return
				}
				delete(p.refreshes, r.Form.Get("refresh_token"))
				p.issue(t, w, "")
			}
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

func (p *idp) issue(t *testing.T, w http.ResponseWriter, nonce string) {
	claims := jwt.MapClaims{"iss": p.URL, "aud": "app", "sub": "ana", "iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(), "acr": "mfa", "amr": []string{"pwd", "otp"}}
	if nonce != "" {
		claims["nonce"] = nonce
	}
	for k, v := range p.claims {
		if v == nil {
			delete(claims, k)
			continue
		}
		claims[k] = v
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodES256, claims)
	tok.Header["kid"] = "k"
	id, err := tok.SignedString(p.key)
	if err != nil {
		t.Error(err)
	}
	refresh := "r" + random()[:10]
	p.refreshes[refresh] = true
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at-" + random()[:6], "token_type": "Bearer", "expires_in": 300, "refresh_token": refresh, "id_token": id})
}

func client(t *testing.T, p *idp) *Client {
	t.Helper()
	prov, err := Discover(context.Background(), p.Client(), p.URL)
	if err != nil {
		t.Fatal(err)
	}
	return &Client{Provider: prov, ClientID: "app", Scopes: []string{"openid"}, HTTP: p.Client()}
}

func browser(t *testing.T) func(string) error {
	return func(u string) error {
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

func TestALoopbackSignInVerifiesPKCEAndTheIDToken(t *testing.T) {
	p := newIDP(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var redirect string
	tok, err := client(t, p).Loopback(ctx, func(u string) error {
		parsed, _ := url.Parse(u)
		redirect = parsed.Query().Get("redirect_uri")
		return browser(t)(u)
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(redirect, "http://127.0.0.1:") || tok.Subject() != "ana" || !tok.AuthInfo().Satisfies("otp") || tok.RefreshToken == "" {
		t.Fatalf("redirect %s, tokens %+v", redirect, tok)
	}
	if _, err := http.Get(redirect); err == nil {
		t.Error("the loopback listener still answers after the sign-in")
	}
}

func TestARedirectWithAnotherStateOrNonceIsRefused(t *testing.T) {
	p := newIDP(t)
	c := client(t, p)
	req := c.Begin("http://127.0.0.1:1/callback")
	if _, err := c.Finish(context.Background(), req, url.Values{"state": {"forged"}, "code": {"x"}}); !errors.Is(err, ErrState) {
		t.Fatalf("forged state: %v", err)
	}
	p.badNonce = true
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := c.Loopback(ctx, browser(t)); err == nil || !strings.Contains(err.Error(), "nonce") {
		t.Fatalf("replayed ID token: %v", err)
	}
}

func TestTheDeviceGrantWaitsForApprovalAndShowsTheCode(t *testing.T) {
	p := newIDP(t)
	var shown DeviceCode
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tok, err := client(t, p).Device(ctx, func(d DeviceCode) { shown = d })
	if err != nil {
		t.Fatal(err)
	}
	if shown.UserCode != "WDJB-MJHT" || tok.Subject() != "ana" || p.polls < 2 {
		t.Fatalf("shown %+v polls %d", shown, p.polls)
	}
}

func TestARefreshTokenWorksOnceAndRevocationReachesTheIssuer(t *testing.T) {
	p := newIDP(t)
	c := client(t, p)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	first, err := c.Loopback(ctx, browser(t))
	if err != nil {
		t.Fatal(err)
	}
	second, err := c.Refresh(ctx, first.RefreshToken, "ana")
	if err != nil || second.RefreshToken == first.RefreshToken || second.Subject() != "ana" {
		t.Fatalf("refresh: %+v %v", second, err)
	}
	if _, err := c.Refresh(ctx, first.RefreshToken, "ana"); err == nil {
		t.Fatal("a rotated refresh token worked twice")
	}
	if err := c.Revoke(ctx, second.RefreshToken, "refresh_token"); err != nil || len(p.revoked) != 1 {
		t.Fatalf("revoke: %v %v", err, p.revoked)
	}
}

func TestDiscoveryRefusesMetadataForAnotherIssuer(t *testing.T) {
	p := newIDP(t)
	if _, err := Discover(context.Background(), p.Client(), p.URL+"/tenant"); err == nil || !strings.Contains(err.Error(), "describes issuer") {
		t.Fatal("accepted metadata of another issuer")
	}
}

func TestTheResourceIndicatorGoesOnEveryAuthorizationAndTokenRequest(t *testing.T) {
	p := newIDP(t)
	c := client(t, p)
	c.Resource = "https://api.example/mcp"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := c.Loopback(ctx, browser(t)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Device(ctx, func(DeviceCode) {}); err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, got := range p.resources {
		if !strings.HasSuffix(got, "="+c.Resource) {
			t.Fatalf("a request went without the resource: %v", p.resources)
		}
	}
	if len(p.resources) < 4 {
		t.Fatalf("requests seen: %v", p.resources)
	}
}

func TestARedirectWithoutStateIsRefusedForASignInThatNeverBegan(t *testing.T) {
	c := client(t, newIDP(t))
	if _, err := c.Finish(context.Background(), Request{}, url.Values{"code": {"x"}}); !errors.Is(err, ErrState) {
		t.Fatalf("empty state against no sign-in: %v", err)
	}
}

func TestAnIDTokenForASignInRequestWithNoNonceIsRefused(t *testing.T) {
	p := newIDP(t)
	c := client(t, p)
	req := c.Begin("http://127.0.0.1:1/callback")
	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := noFollow.Get(req.URL)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	back, _ := url.Parse(res.Header.Get("Location"))
	req.Nonce = ""
	if _, err := c.Finish(context.Background(), req, back.Query()); err == nil || !strings.Contains(err.Error(), "no nonce") {
		t.Fatalf("finish: %v", err)
	}
}

func TestARefreshedIDTokenMustNameTheSameSubject(t *testing.T) {
	p := newIDP(t)
	c := client(t, p)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	first, err := c.Loopback(ctx, browser(t))
	if err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	p.claims = jwt.MapClaims{"sub": "eve"}
	p.mu.Unlock()
	if _, err := c.Refresh(ctx, first.RefreshToken, "ana"); err == nil || !strings.Contains(err.Error(), `names subject "eve"`) {
		t.Fatalf("refresh as another subject: %v", err)
	}
}
