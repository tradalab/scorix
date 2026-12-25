// Package oauth signs a person in from an app or a server: discovery, the authorization code
// grant with PKCE through a loopback redirect, the device grant, refresh and revocation.
package oauth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"

	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/oidc"
)

// Provider is where an issuer takes each step; Discover fills it.
type Provider struct {
	Issuer        string `json:"issuer"`
	AuthURL       string `json:"authorization_endpoint"`
	TokenURL      string `json:"token_endpoint"`
	DeviceURL     string `json:"device_authorization_endpoint"`
	RevocationURL string `json:"revocation_endpoint"`
	EndSessionURL string `json:"end_session_endpoint"`
	JWKSURL       string `json:"jwks_uri"`
	UserInfoURL   string `json:"userinfo_endpoint"`
	// IssParameter says the issuer puts iss on every authorization response (RFC 9207), so
	// Finish refuses a response without it.
	IssParameter bool `json:"authorization_response_iss_parameter_supported"`
}

// Discover reads issuer's OpenID Provider metadata, or its RFC 8414 metadata when it has none,
// and refuses metadata that names another issuer.
func Discover(ctx context.Context, client *http.Client, issuer string) (Provider, error) {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	base := strings.TrimSuffix(issuer, "/")
	var last error
	for _, path := range []string{"/.well-known/openid-configuration", "/.well-known/oauth-authorization-server"} {
		var p Provider
		if err := getJSON(ctx, client, base+path, &p); err != nil {
			last = err
			continue
		}
		if strings.TrimSuffix(p.Issuer, "/") != base {
			return Provider{}, fmt.Errorf("oauth: %s describes issuer %q, not %q", base+path, p.Issuer, issuer)
		}
		if p.AuthURL == "" && p.DeviceURL == "" || p.TokenURL == "" {
			return Provider{}, fmt.Errorf("oauth: %s names no token endpoint or no way to start a sign-in", base+path)
		}
		return p, nil
	}
	return Provider{}, fmt.Errorf("oauth: discovery of %s: %w", issuer, last)
}

func getJSON(ctx context.Context, client *http.Client, u string, into any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("%s answered %d", u, res.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(into)
}

// Client is one registered client of Provider; a native app's has no secret.
type Client struct {
	Provider     Provider
	ClientID     string
	ClientSecret string
	Scopes       []string
	// Resource is the RFC 8707 resource indicator sent on authorization, token and device requests,
	// so the access token is issued for that API alone; empty sends none.
	Resource string
	HTTP     *http.Client
	idsMu    sync.Mutex
	ids      *oidc.Authenticator
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return http.DefaultClient
}

func (c *Client) resource() []oauth2.AuthCodeOption {
	if c.Resource == "" {
		return nil
	}
	return []oauth2.AuthCodeOption{oauth2.SetAuthURLParam("resource", c.Resource)}
}

func (c *Client) config(redirect string) *oauth2.Config {
	return &oauth2.Config{
		ClientID: c.ClientID, ClientSecret: c.ClientSecret, Scopes: c.Scopes, RedirectURL: redirect,
		Endpoint: oauth2.Endpoint{AuthURL: c.Provider.AuthURL, TokenURL: c.Provider.TokenURL, DeviceAuthURL: c.Provider.DeviceURL},
	}
}

func (c *Client) ctx(ctx context.Context) context.Context {
	return context.WithValue(ctx, oauth2.HTTPClient, c.httpClient())
}

// Tokens is what a grant returned; Claims are the verified ID token's, when there was one.
type Tokens struct {
	*oauth2.Token
	IDToken string
	Claims  map[string]any
}

// Subject is who the ID token names, or "" when the grant returned none.
func (t *Tokens) Subject() string {
	s, _ := t.Claims["sub"].(string)
	return s
}

// AuthInfo is how the person signed in, from the ID token's acr, amr and auth_time.
func (t *Tokens) AuthInfo() kernel.AuthInfo {
	info := kernel.AuthInfo{}
	info.Acr, _ = t.Claims["acr"].(string)
	if amr, ok := t.Claims["amr"].([]any); ok {
		for _, m := range amr {
			if s, ok := m.(string); ok {
				info.Amr = append(info.Amr, s)
			}
		}
	}
	if at, ok := t.Claims["auth_time"].(float64); ok {
		info.AuthTime = time.Unix(int64(at), 0)
	}
	return info
}

func random() string {
	var b [32]byte
	_, _ = rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

// Request is one sign-in in flight: send the browser to URL, keep the rest until the redirect.
type Request struct {
	URL, State, Nonce, Verifier, Redirect string
}

// Begin starts an authorization code grant with PKCE S256, a state and a nonce.
func (c *Client) Begin(redirect string, extra ...oauth2.AuthCodeOption) Request {
	r := Request{State: random(), Nonce: random(), Verifier: oauth2.GenerateVerifier(), Redirect: redirect}
	opts := append(append([]oauth2.AuthCodeOption{oauth2.S256ChallengeOption(r.Verifier), oauth2.SetAuthURLParam("nonce", r.Nonce)}, c.resource()...), extra...)
	r.URL = c.config(redirect).AuthCodeURL(r.State, opts...)
	return r
}

// ErrState is Finish's answer to a redirect that does not belong to the Request.
var ErrState = errors.New("oauth: the redirect's state is not this sign-in's")

// ErrIssuer is Finish's answer to a redirect whose iss (RFC 9207) names another issuer, or
// names none when the issuer says it always does.
var ErrIssuer = errors.New("oauth: the redirect did not come from this sign-in's issuer")

// Finish checks the redirect's state and iss, trades its code for tokens and verifies the ID
// token, its nonce included.
func (c *Client) Finish(ctx context.Context, r Request, query url.Values) (*Tokens, error) {
	if r.State == "" || subtle.ConstantTimeCompare([]byte(query.Get("state")), []byte(r.State)) != 1 {
		return nil, ErrState
	}
	if err := c.checkIss(query); err != nil {
		return nil, err
	}
	if e := query.Get("error"); e != "" {
		return nil, fmt.Errorf("oauth: the issuer refused the sign-in: %s %s", e, query.Get("error_description"))
	}
	tok, err := c.config(r.Redirect).Exchange(c.ctx(ctx), query.Get("code"), append(c.resource(), oauth2.VerifierOption(r.Verifier))...)
	if err != nil {
		return nil, fmt.Errorf("oauth: code exchange: %w", err)
	}
	if raw, _ := tok.Extra("id_token").(string); raw != "" && r.Nonce == "" {
		return nil, errors.New("oauth: the sign-in request carries no nonce, so its ID token cannot be tied to it")
	}
	return c.tokens(ctx, tok, r.Nonce)
}

func (c *Client) checkIss(query url.Values) error {
	iss, sent := query["iss"]
	switch {
	case !sent && c.Provider.IssParameter:
		return fmt.Errorf("%w: it names no iss, which %s always sends", ErrIssuer, c.Provider.Issuer)
	case sent && (len(iss) != 1 || iss[0] != c.Provider.Issuer):
		return fmt.Errorf("%w: iss is %q, not %q", ErrIssuer, strings.Join(iss, ","), c.Provider.Issuer)
	}
	return nil
}

func (c *Client) tokens(ctx context.Context, tok *oauth2.Token, nonce string) (*Tokens, error) {
	out := &Tokens{Token: tok}
	raw, _ := tok.Extra("id_token").(string)
	if raw == "" {
		return out, nil
	}
	c.idsMu.Lock()
	if c.ids == nil {
		ids, err := oidc.New(oidc.Config{Issuer: c.Provider.Issuer, Audiences: []string{c.ClientID}, JWKSURL: c.Provider.JWKSURL, UserClaim: "sub", Token: oidc.IDToken, HTTPClient: c.httpClient()})
		if err != nil {
			c.idsMu.Unlock()
			return nil, err
		}
		c.ids = ids
	}
	ids := c.ids
	c.idsMu.Unlock()
	vctx, err := ids.Authenticate(ctx, kernel.Call{Header: http.Header{"Authorization": {"Bearer " + raw}}})
	if err != nil {
		return nil, fmt.Errorf("oauth: the ID token: %w", err)
	}
	id, _ := oidc.IdentityFrom(vctx)
	if err := c.checkIDClaims(id.Claims); err != nil {
		return nil, err
	}
	if got, _ := id.Claims["nonce"].(string); nonce != "" && subtle.ConstantTimeCompare([]byte(got), []byte(nonce)) != 1 {
		return nil, errors.New("oauth: the ID token's nonce is not this sign-in's")
	}
	out.IDToken, out.Claims = raw, id.Claims
	return out, nil
}

func (c *Client) checkIDClaims(claims map[string]any) error {
	if _, ok := claims["iat"].(float64); !ok {
		return errors.New("oauth: the ID token has no iat")
	}
	azp, named := claims["azp"].(string)
	if named && azp != c.ClientID {
		return fmt.Errorf("oauth: the ID token was issued to client %q, not %q", azp, c.ClientID)
	}
	if aud, many := claims["aud"].([]any); many && len(aud) > 1 && !named {
		return errors.New("oauth: the ID token names several audiences and no azp")
	}
	return nil
}

const donePage = "<!doctype html><title>Signed in</title><p>You can close this tab and go back to the app.</p>"

// Loopback signs in through the system browser and a redirect to 127.0.0.1 on a free port
// (RFC 8252). open shows the person the URL; the listener takes one redirect and closes.
func (c *Client) Loopback(ctx context.Context, open func(url string) error, extra ...oauth2.AuthCodeOption) (*Tokens, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	defer func() { _ = ln.Close() }()
	req := c.Begin(fmt.Sprintf("http://%s/callback", ln.Addr()), extra...)
	got := make(chan url.Values, 1)
	srv := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/callback" || r.URL.Query().Get("state") != req.State {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Length", strconv.Itoa(len(donePage)))
		_, _ = io.WriteString(w, donePage)
		_ = http.NewResponseController(w).Flush()
		select {
		case got <- r.URL.Query():
		default:
		}
	})}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close() }()
	if err := open(req.URL); err != nil {
		return nil, err
	}
	select {
	case q := <-got:
		return c.Finish(ctx, req, q)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// DeviceCode is what the person must type, and where.
type DeviceCode struct {
	UserCode                string    `json:"user_code"`
	VerificationURI         string    `json:"verification_uri"`
	VerificationURIComplete string    `json:"verification_uri_complete,omitempty"`
	Expires                 time.Time `json:"expires"`
}

// Device signs in with the device grant (RFC 8628): show gets the code to show the person, and
// Device waits, at the interval the issuer asks, until they approve, refuse or the code expires.
func (c *Client) Device(ctx context.Context, show func(DeviceCode)) (*Tokens, error) {
	if c.Provider.DeviceURL == "" {
		return nil, errors.New("oauth: the issuer offers no device grant")
	}
	cfg := c.config("")
	da, err := cfg.DeviceAuth(c.ctx(ctx), c.resource()...)
	if err != nil {
		return nil, fmt.Errorf("oauth: device authorization: %w", err)
	}
	show(DeviceCode{UserCode: da.UserCode, VerificationURI: da.VerificationURI, VerificationURIComplete: da.VerificationURIComplete, Expires: da.Expiry})
	tok, err := cfg.DeviceAccessToken(c.ctx(ctx), da, c.resource()...)
	if err != nil {
		return nil, fmt.Errorf("oauth: device grant: %w", err)
	}
	return c.tokens(ctx, tok, "")
}

// Refresh trades a refresh token for new tokens; keep the refresh token returned, as the issuer
// may rotate it. A new ID token must name subject, the sign-in's sub, when subject is not empty.
func (c *Client) Refresh(ctx context.Context, refresh, subject string) (*Tokens, error) {
	tok, err := c.config("").TokenSource(c.ctx(ctx), &oauth2.Token{RefreshToken: refresh, Expiry: time.Unix(1, 0)}).Token()
	if err != nil {
		return nil, fmt.Errorf("oauth: refresh: %w", err)
	}
	out, err := c.tokens(ctx, tok, "")
	if err != nil {
		return nil, err
	}
	if out.IDToken != "" && subject != "" && out.Subject() != subject {
		return nil, fmt.Errorf("oauth: the refreshed ID token names subject %q, not %q", out.Subject(), subject)
	}
	return out, nil
}

// Revoke asks the issuer to forget token (RFC 7009); hint is "refresh_token" or "access_token".
// An issuer with no revocation endpoint is not an error.
func (c *Client) Revoke(ctx context.Context, token, hint string) error {
	if c.Provider.RevocationURL == "" || token == "" {
		return nil
	}
	form := url.Values{"token": {token}, "client_id": {c.ClientID}}
	if hint != "" {
		form.Set("token_type_hint", hint)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Provider.RevocationURL, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if c.ClientSecret != "" {
		req.SetBasicAuth(url.QueryEscape(c.ClientID), url.QueryEscape(c.ClientSecret))
	}
	res, err := c.httpClient().Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("oauth: revocation answered %d", res.StatusCode)
	}
	return nil
}

// Option adds a parameter to the authorization request, such as Param("acr_values", "mfa").
type Option = oauth2.AuthCodeOption

// Param is an Option that sets one authorization request parameter.
func Param(key, value string) Option { return oauth2.SetAuthURLParam(key, value) }
