// Package webauth decides who a browser in web mode is: a session it signed in, an identity
// proxy in front of the app, or the shared web token.
package webauth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/oidc"
)

// Proxy is an identity-aware proxy whose signed assertion reaches the app in Header.
type Proxy struct {
	Preset    string
	Issuer    string
	Audience  string
	JWKSURL   string
	Header    string
	UserClaim string
	Leeway    time.Duration
	Client    *http.Client
}

var presets = map[string]Proxy{
	"cloudflare-access": {Header: "Cf-Access-Jwt-Assertion", JWKSURL: "{issuer}/cdn-cgi/access/certs", UserClaim: "email"},
	"pomerium":          {Header: "X-Pomerium-Jwt-Assertion", JWKSURL: "{issuer}/.well-known/pomerium/jwks.json", UserClaim: "email"},
	"oauth2-proxy":      {Header: "Authorization", UserClaim: "email"},
	"custom":            {UserClaim: "email"},
}

func (p Proxy) resolved() (Proxy, error) {
	base, ok := presets[p.Preset]
	if !ok {
		return p, fmt.Errorf("webauth: proxy preset %q is not one of cloudflare-access, pomerium, oauth2-proxy, custom", p.Preset)
	}
	if p.Header == "" {
		p.Header = base.Header
	}
	if p.UserClaim == "" {
		p.UserClaim = base.UserClaim
	}
	if p.JWKSURL == "" && base.JWKSURL != "" {
		issuer := strings.TrimSuffix(p.Issuer, "/")
		if !strings.Contains(issuer, "://") {
			issuer = "https://" + issuer
		}
		p.JWKSURL = strings.ReplaceAll(base.JWKSURL, "{issuer}", issuer)
	}
	switch {
	case p.Issuer == "":
		return p, errors.New("webauth: the proxy needs an issuer (SCORIX_WEB_PROXY_ISSUER)")
	case p.Audience == "":
		return p, errors.New("webauth: the proxy needs an audience (SCORIX_WEB_PROXY_AUDIENCE); without it a token for any app behind the same proxy would pass")
	case p.Header == "":
		return p, errors.New("webauth: a custom proxy needs the header its assertion arrives in (SCORIX_WEB_PROXY_HEADER)")
	}
	return p, nil
}

// NewProxy checks p and returns an Authenticator that verifies its assertion's signature,
// issuer, audience and expiry; a call without the header is kernel.ErrNotMine.
func NewProxy(p Proxy) (kernel.Authenticator, error) {
	p, err := p.resolved()
	if err != nil {
		return nil, err
	}
	v, err := oidc.New(oidc.Config{Issuer: p.Issuer, Audiences: []string{p.Audience}, JWKSURL: p.JWKSURL, UserClaim: p.UserClaim, Token: oidc.AnyToken, Leeway: p.Leeway, HTTPClient: p.Client})
	if err != nil {
		return nil, err
	}
	return kernel.AuthenticatorFunc(func(ctx context.Context, call kernel.Call) (context.Context, error) {
		raw := call.Header.Get(p.Header)
		if raw == "" {
			return nil, kernel.ErrNotMine
		}
		if scheme, rest, ok := strings.Cut(raw, " "); ok && strings.EqualFold(scheme, "bearer") {
			raw = rest
		}
		ctx, err := v.Authenticate(ctx, kernel.Call{Procedure: call.Procedure, Header: http.Header{"Authorization": {"Bearer " + raw}}})
		if err != nil {
			return nil, err
		}
		if id, ok := oidc.IdentityFrom(ctx); ok {
			ctx = kernel.WithAuthInfo(ctx, infoOf(id))
		}
		return ctx, nil
	}), nil
}

func infoOf(id oidc.Identity) kernel.AuthInfo {
	info := kernel.AuthInfo{}
	info.Acr, _ = id.Claims["acr"].(string)
	if amr, ok := id.Claims["amr"].([]any); ok {
		for _, m := range amr {
			if s, ok := m.(string); ok {
				info.Amr = append(info.Amr, s)
			}
		}
	}
	if at, ok := id.Claims["auth_time"].(float64); ok {
		info.AuthTime = time.Unix(int64(at), 0)
	}
	return info
}

// TrustedHeader names the caller from an unsigned header, such as Tailscale-User-Login, but only
// on a call whose Peer is inside one of from; the header from anywhere else is refused.
func TrustedHeader(header string, from []netip.Prefix) kernel.Authenticator {
	return kernel.AuthenticatorFunc(func(ctx context.Context, call kernel.Call) (context.Context, error) {
		user := strings.TrimSpace(call.Header.Get(header))
		if user == "" {
			return nil, kernel.ErrNotMine
		}
		peer, err := netip.ParseAddrPort(call.Peer)
		if err != nil || !slices.ContainsFunc(from, func(p netip.Prefix) bool { return p.Contains(peer.Addr().Unmap()) }) {
			return nil, fault.Errorf(fault.CodeUnauthenticated, "%s came from %s, which is not a trusted proxy", header, call.Peer)
		}
		return kernel.WithPrincipal(ctx, kernel.Principal{Kind: kernel.User, ID: user}), nil
	})
}
