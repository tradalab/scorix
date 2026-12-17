package app

import (
	"context"
	"net/http"

	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/webreq"
	"github.com/tradalab/scorix/webtoken"
)

const webTokenCookie = webtoken.LegacyCookie

const closeSessionEnded = 4401

var tokenPrincipal = webtoken.Principal

type tokenAuth struct{ secret string }

var (
	_ Auth         = (*tokenAuth)(nil)
	_ AuthSessions = (*tokenAuth)(nil)
)

func (t *tokenAuth) authenticator() kernel.Authenticator {
	return webtoken.Token(t.secret, webTokenCookie)
}

func (t *tokenAuth) inQuery(r *http.Request) bool {
	q := r.URL.Query().Get("token")
	return q != "" && t.secret != "" && webtoken.Equal(t.secret, q)
}

func (t *tokenAuth) SeamVersion() int { return AuthSeamVersion }

func (t *tokenAuth) Attach(_ *App, h AuthHost) error {
	t.secret = h.WebToken
	return nil
}

func (t *tokenAuth) Prepare() (bool, bool, error) {
	return t.secret != "", false, nil
}

func (t *tokenAuth) Open(context.Context, bool) (AuthzParts, error) { return AuthzParts{}, nil }

func (t *tokenAuth) Caller(r *http.Request) (context.Context, bool, error) {
	ctx := r.Context()
	if t.secret == "" {
		return kernel.WithPrincipal(ctx, LocalPrincipal()), false, nil
	}
	authed, err := kernel.Chain(t.authenticator()).Authenticate(ctx, kernel.Call{Header: r.Header, Peer: r.RemoteAddr, Secure: webreq.Of(r).Secure()})
	if err == nil {
		return authed, false, nil
	}
	if t.inQuery(r) {
		return kernel.WithPrincipal(ctx, tokenPrincipal), true, nil
	}
	return nil, false, err
}

func (t *tokenAuth) StartSession(w http.ResponseWriter, r *http.Request, _ context.Context) error {
	http.SetCookie(w, &http.Cookie{Name: webTokenCookie, Value: t.secret, Path: "/", HttpOnly: true,
		Secure: webreq.Of(r).Secure(), SameSite: http.SameSiteStrictMode})
	return nil
}

func (t *tokenAuth) Close() {}
