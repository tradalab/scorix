package oauth

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func (p *idp) set(change func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	change()
}

func loopback(t *testing.T, p *idp) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := client(t, p).Loopback(ctx, browser(t))
	return err
}

func TestACodeFromAnotherIssuerIsRefused(t *testing.T) {
	p := newIDP(t)
	p.set(func() { p.issParam = "https://evil.example" })
	if err := loopback(t, p); !errors.Is(err, ErrIssuer) {
		t.Fatalf("a redirect naming another issuer: %v", err)
	}
	c := client(t, p)
	req := c.Begin("http://127.0.0.1:1/callback")
	q := url.Values{"state": {req.State}, "code": {"x"}, "error": {"access_denied"}, "iss": {"https://evil.example"}}
	if _, err := c.Finish(context.Background(), req, q); !errors.Is(err, ErrIssuer) {
		t.Fatalf("an error response naming another issuer: %v", err)
	}
	p.set(func() { p.issParam = p.URL })
	if err := loopback(t, p); err != nil {
		t.Fatalf("a redirect naming this issuer: %v", err)
	}
}

func TestAnIssuerThatAlwaysSendsIssMustSendIt(t *testing.T) {
	p := newIDP(t)
	p.set(func() { p.alwaysIss = true })
	if err := loopback(t, p); !errors.Is(err, ErrIssuer) {
		t.Fatalf("a redirect with no iss: %v", err)
	}
	p.set(func() { p.issParam = p.URL })
	if err := loopback(t, p); err != nil {
		t.Fatal(err)
	}
}

func TestAnIDTokenForAnotherAuthorizedPartyIsRefused(t *testing.T) {
	p := newIDP(t)
	p.set(func() { p.claims = jwt.MapClaims{"azp": "other"} })
	if err := loopback(t, p); err == nil || !strings.Contains(err.Error(), "issued to client") {
		t.Fatalf("azp of another client: %v", err)
	}
	p.set(func() { p.claims = jwt.MapClaims{"aud": []string{"app", "other"}} })
	if err := loopback(t, p); err == nil || !strings.Contains(err.Error(), "no azp") {
		t.Fatalf("several audiences and no azp: %v", err)
	}
	p.set(func() { p.claims = jwt.MapClaims{"aud": []string{"app", "other"}, "azp": "app"} })
	if err := loopback(t, p); err != nil {
		t.Fatal(err)
	}
}

func TestAnIDTokenWithoutIatIsRefused(t *testing.T) {
	p := newIDP(t)
	p.set(func() { p.claims = jwt.MapClaims{"iat": nil} })
	if err := loopback(t, p); err == nil || !strings.Contains(err.Error(), "iat") {
		t.Fatalf("no iat: %v", err)
	}
}
