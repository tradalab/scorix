// Package txtoken carries the person behind a call from one service to the next as a short-lived
// Transaction Token (draft-ietf-oauth-transaction-tokens), signed by the service that mints it.
package txtoken

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/observe"
	"github.com/tradalab/scorix/oidc"
)

// Header is the request header a Transaction Token travels in.
const Header = "Txn-Token"

// ErrNoSubject is Mint's answer when ctx names no person or agent to carry.
var ErrNoSubject = errors.New("txtoken: the call has no signed-in subject to carry")

// Issuer mints tokens with Key, an ES256 key, as Issuer; TTL zero means 60 seconds.
type Issuer struct {
	Key    *ecdsa.PrivateKey
	KeyID  string
	Issuer string
	TTL    time.Duration
	now    func() time.Time
}

type actor struct {
	Sub  string `json:"sub"`
	Kind string `json:"kind,omitempty"`
	Act  *actor `json:"act,omitempty"`
}

func kindOf(p kernel.Principal) string {
	if p.Kind == kernel.User {
		return ""
	}
	return string(p.Kind)
}

// Mint signs a token for the service aud that names ctx's subject: the first of its act chain,
// or its Principal; the rest of the chain becomes the RFC 8693 act claim. WithAbilities and
// WithConfirmed cross too.
func (i *Issuer) Mint(ctx context.Context, aud string) (string, error) {
	chain := kernel.ActFrom(ctx)
	if len(chain) == 0 {
		p, ok := kernel.PrincipalFrom(ctx)
		if !ok {
			return "", ErrNoSubject
		}
		chain = []kernel.Principal{p}
	}
	if chain[0].Kind != kernel.User && chain[0].Kind != kernel.Agent {
		return "", ErrNoSubject
	}
	if i.Key == nil || i.Key.Curve != elliptic.P256() {
		return "", errors.New("txtoken: Issuer.Key must be a P-256 key for ES256")
	}
	now := time.Now
	if i.now != nil {
		now = i.now
	}
	ttl := i.TTL
	if ttl <= 0 {
		ttl = time.Minute
	}
	var id [16]byte
	_, _ = rand.Read(id[:])
	t := now()
	scope := kernel.ProcedureFrom(ctx)
	if scope == "" {
		scope = aud
	}
	claims := jwt.MapClaims{
		"iss": i.Issuer, "aud": aud, "sub": chain[0].ID, "iat": t.Unix(), "exp": t.Add(ttl).Unix(),
		"txn": base64.RawURLEncoding.EncodeToString(id[:]), "scope": scope, "req_wl": i.Issuer,
	}
	tctx := map[string]any{}
	if k := kindOf(chain[0]); k != "" {
		tctx["sub_kind"] = k
	}
	if a, ok := kernel.AbilitiesFrom(ctx); ok {
		tctx["abilities"] = append([]string{}, a...)
	}
	if kernel.ConfirmedFrom(ctx) {
		tctx["confirmed"] = true
	}
	if len(tctx) > 0 {
		claims["tctx"] = tctx
	}
	var act *actor
	for _, p := range chain[1:] {
		act = &actor{Sub: p.ID, Kind: kindOf(p), Act: act}
	}
	if act != nil {
		claims["act"] = act
	}
	if info, ok := kernel.AuthInfoFrom(ctx); ok {
		authn := map[string]any{}
		if info.Acr != "" {
			authn["acr"] = info.Acr
		}
		if len(info.Amr) > 0 {
			authn["amr"] = info.Amr
		}
		if !info.AuthTime.IsZero() {
			authn["auth_time"] = info.AuthTime.Unix()
		}
		if len(authn) > 0 {
			claims["rctx"] = map[string]any{"authn": authn}
		}
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodES256, claims)
	tok.Header["kid"] = i.KeyID
	tok.Header["typ"] = "txntoken+jwt"
	return tok.SignedString(i.Key)
}

// ClientHeader is a transport/connect ClientOptions.Header that adds a token for aud to every
// call whose ctx has a subject, and adds nothing to one that has none. A token that cannot be
// minted is sent as a value every receiver refuses, so the call never runs as the bare service.
func (i *Issuer) ClientHeader(aud string) func(ctx context.Context, h http.Header) {
	return func(ctx context.Context, h http.Header) {
		tok, err := i.Mint(ctx, aud)
		switch {
		case err == nil:
			h.Set(Header, tok)
		case !errors.Is(err, ErrNoSubject):
			observe.Log(ctx).Error("txtoken: the call's subject could not be carried, so the call will be refused", "aud", aud, "err", err)
			h.Set(Header, unminted)
		}
	}
}

const unminted = "unminted"

// JWKS serves the public key, for the receiving services' Verifier to read.
func (i *Issuer) JWKS() http.Handler {
	b64 := base64.RawURLEncoding.EncodeToString
	body, _ := json.Marshal(map[string]any{"keys": []map[string]string{{
		"kty": "EC", "crv": "P-256", "kid": i.KeyID, "use": "sig", "alg": "ES256",
		"x": b64(i.Key.X.FillBytes(make([]byte, 32))), "y": b64(i.Key.Y.FillBytes(make([]byte, 32))),
	}}})
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "max-age=300")
		_, _ = w.Write(body)
	})
}

// Authenticator admits a call only once Service names it a service, and then, when the call
// carries a token from one of Issuers (iss to its JWKS URL) for Audience, as the token's subject,
// with the calling service last in its act chain. A call without a token stays the service's.
type Authenticator struct {
	Service  kernel.Authenticator
	Audience string
	Issuers  map[string]string
	Client   *http.Client
	verify   map[string]*oidc.Authenticator
}

// NewAuthenticator checks a and readies a verifier per issuer; it does not fetch keys yet.
func NewAuthenticator(a Authenticator) (*Authenticator, error) {
	switch {
	case a.Service == nil:
		return nil, errors.New("txtoken: Authenticator.Service is required; a token is trusted only from a caller known to be a service")
	case a.Audience == "":
		return nil, errors.New("txtoken: Authenticator.Audience is required")
	case len(a.Issuers) == 0:
		return nil, errors.New("txtoken: Authenticator.Issuers is required")
	}
	a.verify = map[string]*oidc.Authenticator{}
	for iss, jwks := range a.Issuers {
		v, err := oidc.New(oidc.Config{Issuer: iss, Audiences: []string{a.Audience}, JWKSURL: jwks, UserClaim: "sub", Token: oidc.AnyToken, Leeway: 5 * time.Second, HTTPClient: a.Client})
		if err != nil {
			return nil, err
		}
		a.verify[iss] = v
	}
	return &a, nil
}

func (a *Authenticator) Authenticate(ctx context.Context, call kernel.Call) (context.Context, error) {
	ctx, err := a.Service.Authenticate(ctx, call)
	if err != nil {
		return nil, err
	}
	svc, _ := kernel.PrincipalFrom(ctx)
	if svc.Kind != kernel.Service {
		return nil, fault.Errorf(fault.CodeUnauthenticated, "a %s may not present a transaction token; only a service may", svc.Kind)
	}
	raw := call.Header.Get(Header)
	if raw == "" {
		return ctx, nil
	}
	var unverified jwt.MapClaims
	head, _, err := jwt.NewParser().ParseUnverified(raw, &unverified)
	if err != nil {
		return nil, fault.Errorf(fault.CodeUnauthenticated, "the transaction token is not a JWT: %v", err)
	}
	if typ, _ := head.Header["typ"].(string); typ != "txntoken+jwt" {
		return nil, fault.Errorf(fault.CodeUnauthenticated, "the transaction token has typ %q, not txntoken+jwt", typ)
	}
	iss, _ := unverified["iss"].(string)
	v, ok := a.verify[iss]
	if !ok {
		return nil, fault.Errorf(fault.CodeUnauthenticated, "the transaction token is from %q, which this service does not trust", iss)
	}
	vctx, err := v.Authenticate(ctx, kernel.Call{Procedure: call.Procedure, Header: http.Header{"Authorization": {"Bearer " + raw}}})
	if err != nil {
		return nil, err
	}
	id, _ := oidc.IdentityFrom(vctx)
	for _, c := range []string{"txn", "scope", "req_wl"} {
		if v, _ := id.Claims[c].(string); v == "" {
			return nil, fault.Errorf(fault.CodeUnauthenticated, "the transaction token lacks %s, which draft-ietf-oauth-transaction-tokens requires", c)
		}
	}
	sub := kernel.Principal{Kind: kernel.User, ID: id.UserID}
	tctx, _ := id.Claims["tctx"].(map[string]any)
	if k, _ := tctx["sub_kind"].(string); k != "" {
		sub.Kind = kernel.Kind(k)
	}
	if sub.Kind != kernel.User && sub.Kind != kernel.Agent {
		return nil, fault.Errorf(fault.CodeUnauthenticated, "the transaction token names a %s, not a person or agent", sub.Kind)
	}
	chain := []kernel.Principal{sub}
	actors, err := actorsOf(id.Claims["act"])
	if err != nil {
		return nil, err
	}
	chain = append(append(chain, actors...), svc)
	info := kernel.AuthInfo{}
	rctx, _ := id.Claims["rctx"].(map[string]any)
	authn, _ := rctx["authn"].(map[string]any)
	info.Acr, _ = authn["acr"].(string)
	if amr, ok := authn["amr"].([]any); ok {
		for _, m := range amr {
			if s, ok := m.(string); ok {
				info.Amr = append(info.Amr, s)
			}
		}
	}
	if at, ok := authn["auth_time"].(float64); ok {
		info.AuthTime = time.Unix(int64(at), 0)
	}
	ctx = kernel.WithAuthInfo(kernel.WithAct(ctx, chain), info)
	if raw, limited := tctx["abilities"]; limited {
		abilities, err := abilitiesOf(raw)
		if err != nil {
			return nil, err
		}
		ctx = kernel.WithAbilities(ctx, abilities)
	}
	if confirmed, _ := tctx["confirmed"].(bool); confirmed {
		ctx = kernel.WithConfirmed(ctx)
	}
	return kernel.WithPrincipal(ctx, sub), nil
}

func abilitiesOf(raw any) ([]string, error) {
	list, ok := raw.([]any)
	out := make([]string, 0, len(list))
	for _, v := range list {
		s, isString := v.(string)
		ok = ok && isString
		out = append(out, s)
	}
	if !ok {
		return nil, fault.New(fault.CodeUnauthenticated, "the transaction token's abilities are malformed")
	}
	return out, nil
}

func actorsOf(raw any) ([]kernel.Principal, error) {
	var out []kernel.Principal
	for depth := 0; raw != nil; depth++ {
		m, ok := raw.(map[string]any)
		sub, _ := m["sub"].(string)
		if !ok || sub == "" || depth > 8 {
			return nil, fault.New(fault.CodeUnauthenticated, "the transaction token's act claim is malformed")
		}
		p := kernel.Principal{Kind: kernel.User, ID: sub}
		if k, _ := m["kind"].(string); k != "" {
			p.Kind = kernel.Kind(k)
		}
		out = append(out, p)
		raw = m["act"]
	}
	slices.Reverse(out)
	return out, nil
}

// LoadKey reads an ES256 private key from PEM, as an EC or PKCS #8 block.
func LoadKey(pemText []byte) (*ecdsa.PrivateKey, error) {
	k, err := jwt.ParseECPrivateKeyFromPEM(pemText)
	if err != nil {
		return nil, fmt.Errorf("txtoken: the signing key: %w", err)
	}
	if k.Curve != elliptic.P256() {
		return nil, fmt.Errorf("txtoken: the signing key is on %s, not P-256", strings.TrimSpace(k.Curve.Params().Name))
	}
	return k, nil
}
