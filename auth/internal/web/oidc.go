package web

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/oauth"
	"github.com/tradalab/scorix/observe"
	"github.com/tradalab/scorix/oidc"
)

// Provider is one OpenID Provider a browser signs in at as a confidential client (the BFF
// pattern): the tokens stay on the server and the browser holds only the session cookie.
// Name is "" for the unnamed SCORIX_WEB_OIDC_* set; Label is the text of its button.
type Provider struct {
	Name         string
	Label        string
	Issuer       string
	ClientID     string
	ClientSecret string
	Scopes       []string
	RedirectURL  string
	UserClaim    string
	GroupsClaim  string
	HTTP         *http.Client
	Admit        Admission
	MFA          AcceptedMFA
}

// Admission limits who a Provider signs in, the first time only when a directory keeps users:
// a group of AllowedGroups, a verified email in AllowedDomains. Approval creates the user disabled;
// EmailTrusted takes an email as verified when the provider sends no email_verified claim.
type Admission struct {
	AllowedGroups  []string
	AllowedDomains []string
	Approval       bool
	EmailTrusted   bool
}

// AcceptedMFA are the acr and amr values of a Provider that count as the app's second factor
// level; with either set the session's acr is the app's when one matches and never otherwise.
type AcceptedMFA struct {
	ACR []string
	AMR []string
}

const (
	backchannelURI = "http://schemas.openid.net/event/backchannel-logout"
	logoutTyp      = "logout+jwt"
	kindLogoutJTI  = "logout.jti"
	oidcSource     = "oidc:"
)

type provider struct {
	cfg    Provider
	mu     sync.Mutex
	client *oauth.Client
	logout *oidc.Authenticator
}

type pendingOIDC struct {
	p       *provider
	req     oauth.Request
	fresh   bool
	next    string
	ip      string
	expires time.Time
}

func newProvider(cfg Provider) (*provider, error) {
	env := ProviderEnv(strings.ToUpper(cfg.Name))
	switch {
	case cfg.Issuer == "":
		return nil, fmt.Errorf("web: %sISSUER is required", env)
	case cfg.ClientID == "":
		return nil, fmt.Errorf("web: %sCLIENT_ID is required", env)
	}
	if len(cfg.Scopes) == 0 {
		cfg.Scopes = []string{"openid", "profile", "email"}
	}
	if !slices.Contains(cfg.Scopes, "openid") {
		cfg.Scopes = append([]string{"openid"}, cfg.Scopes...)
	}
	if cfg.UserClaim == "" {
		cfg.UserClaim = "sub"
	}
	if cfg.GroupsClaim == "" {
		cfg.GroupsClaim = "groups"
	}
	if cfg.Label == "" {
		cfg.Label = cfg.Name
	}
	if cfg.Label == "" {
		if u, err := url.Parse(cfg.Issuer); err == nil && u.Host != "" {
			cfg.Label = u.Host
		} else {
			cfg.Label = cfg.Issuer
		}
	}
	domains := make([]string, 0, len(cfg.Admit.AllowedDomains))
	for _, d := range cfg.Admit.AllowedDomains {
		domains = append(domains, strings.ToLower(strings.TrimSpace(d)))
	}
	cfg.Admit.AllowedDomains = domains
	return &provider{cfg: cfg}, nil
}

func (p *provider) oauthClient(ctx context.Context) (*oauth.Client, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.client != nil {
		return p.client, nil
	}
	prov, err := oauth.Discover(ctx, p.cfg.HTTP, p.cfg.Issuer)
	if err != nil {
		return nil, err
	}
	lo, err := oidc.New(oidc.Config{Issuer: prov.Issuer, Audiences: []string{p.cfg.ClientID}, JWKSURL: prov.JWKSURL, UserClaim: "iss", Token: oidc.EventToken, HTTPClient: p.cfg.HTTP})
	if err != nil {
		return nil, err
	}
	p.client = &oauth.Client{Provider: prov, ClientID: p.cfg.ClientID, ClientSecret: p.cfg.ClientSecret, Scopes: p.cfg.Scopes, HTTP: p.cfg.HTTP}
	p.logout = lo
	return p.client, nil
}

func (p *provider) ready() (*oauth.Client, *oidc.Authenticator) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.client, p.logout
}

func (s *Server) provider(name string) *provider {
	for _, p := range s.providers {
		if p.cfg.Name == name {
			return p
		}
	}
	if name == "" && len(s.providers) > 0 {
		return s.providers[0]
	}
	return nil
}

func (s *Server) loginPage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	_, asked := q["provider"]
	if asked || q.Get("acr_values") != "" || q.Get("max_age") != "" || (!s.Local() && len(s.providers) == 1) {
		p := s.provider(q.Get("provider"))
		if !asked {
			if mine := s.sessionProvider(r); mine != nil {
				p = mine
			}
		}
		if p == nil {
			http.Error(w, "no such sign-in provider", http.StatusNotFound)
			return
		}
		s.beginOIDC(w, r, p)
		return
	}
	s.renderLogin(w, r, http.StatusOK, "", q.Get("next"))
}

func (s *Server) renderLogin(w http.ResponseWriter, r *http.Request, status int, msg, next string) {
	t := s.texts(r)
	v := view{T: t, Title: t.Get("title_login"), Error: msg, Next: next}
	if s.Local() {
		v.Action, v.Submit = s.Path("/login"), t.Get("sign_in")
		v.Fields = []field{
			{Name: "username", Type: "text", Label: t.Get("login"), Auto: "username", Required: true, Focus: true},
			{Name: "password", Type: "password", Label: t.Get("password"), Auto: "current-password", Required: true},
		}
	}
	if s.Passkeys() {
		v.Passkey = s.passkeyButton(t, ceremonyLogin)
	}
	if s.magicOn() {
		v.Links = append(v.Links, button{Label: t.Get("magic_offer"), URL: s.Path("/magic?") + url.Values{"next": {LocalPath(next)}}.Encode()})
	}
	if s.resetOn() {
		v.Links = append(v.Links, button{Label: t.Get("forgot_offer"), URL: s.Path(forgotPath)})
	}
	for _, p := range s.providers {
		q := url.Values{"provider": {p.cfg.Name}, "next": {LocalPath(next)}}
		v.Providers = append(v.Providers, button{Label: t.Get("continue_with", "name", p.cfg.Label), URL: s.Path("/login?") + q.Encode()})
	}
	s.render(w, r, status, v)
}

func (s *Server) beginOIDC(w http.ResponseWriter, r *http.Request, p *provider) {
	c, err := p.oauthClient(r.Context())
	if err != nil {
		http.Error(w, "the sign-in provider cannot be reached: "+err.Error(), http.StatusBadGateway)
		return
	}
	redirect := p.cfg.RedirectURL
	if redirect == "" {
		redirect = origin(r) + s.Path(callbackPath)
	}
	var extra []oauth.Option
	q := r.URL.Query()
	if acr := q.Get("acr_values"); acr != "" {
		if acr == s.acr() && len(p.cfg.MFA.ACR) > 0 {
			acr = strings.Join(p.cfg.MFA.ACR, " ")
		}
		extra = append(extra, oauth.Param("acr_values", acr), oauth.Param("max_age", "0"))
	} else if q.Get("max_age") != "" {
		extra = append(extra, oauth.Param("max_age", "0"))
	}
	req := c.Begin(redirect, extra...)
	now, ip := s.now(), s.opts.ClientIP.Of(r)
	if err := s.keepOIDC(r.Context(), req.State, pendingOIDC{p: p, req: req, fresh: q.Get("max_age") != "", next: LocalPath(q.Get("next")), ip: ip, expires: now.Add(pendingTimeout)}); err != nil {
		s.unavailable(w, r, s.texts(r), err)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: s.cookie(r, loginCookie), Value: req.State, Path: s.cookiePath(), HttpOnly: true, Secure: secure(r), SameSite: http.SameSiteLaxMode, MaxAge: int(pendingTimeout.Seconds())})
	http.Redirect(w, r, req.URL, http.StatusFound)
}

func (s *Server) callback(w http.ResponseWriter, r *http.Request) {
	state := r.URL.Query().Get("state")
	bound, err := r.Cookie(s.cookie(r, loginCookie))
	if err != nil || bound.Value != state {
		http.Error(w, "this sign-in was not started in this browser", http.StatusBadRequest)
		return
	}
	pend, ok := s.takeOIDC(r.Context(), state)
	var c *oauth.Client
	if ok {
		c, _ = pend.p.oauthClient(r.Context())
	}
	if !ok || s.now().After(pend.expires) || c == nil {
		http.Error(w, "this sign-in has expired; start again", http.StatusBadRequest)
		return
	}
	tok, err := c.Finish(r.Context(), pend.req, r.URL.Query())
	if err != nil {
		http.Error(w, "sign-in failed: "+err.Error(), http.StatusUnauthorized)
		return
	}
	claim, _ := tok.Claims[pend.p.cfg.UserClaim].(string)
	if claim == "" {
		http.Error(w, fmt.Sprintf("sign-in failed: the ID token has no %s claim", pend.p.cfg.UserClaim), http.StatusUnauthorized)
		return
	}
	in := oidcSignIn{
		Provider: pend.p.cfg.Name,
		Issuer:   c.Provider.Issuer,
		Subject:  tok.Subject(),
		Claim:    claim,
		Claims:   tok.Claims,
		Info:     pend.p.authInfo(tok.AuthInfo(), s.acr()),
		Groups:   oidc.ClaimStrings(tok.Claims, pend.p.cfg.GroupsClaim),
		SID:      claimString(tok.Claims, "sid"),
		IDToken:  tok.IDToken,
		Next:     pend.next,
	}
	http.SetCookie(w, &http.Cookie{Name: s.cookie(r, loginCookie), Path: s.cookiePath(), MaxAge: -1, HttpOnly: true, Secure: secure(r)})
	if pend.fresh && s.now().Sub(in.Info.AuthTime) > recentSignIn {
		s.refuseOIDC(w, r, notConfirmed{pend.p.cfg.Label})
		return
	}
	userID := claim
	if dir := s.directory(); dir == nil {
		if err := pend.p.admits(in.Claims); err != nil {
			s.refuseOIDC(w, r, err)
			return
		}
	} else {
		u, err := s.accountFor(r.Context(), dir, pend.p, in, false)
		var offer linkOffer
		switch {
		case errors.As(err, &offer):
			s.offerLink(w, r, in, offer)
			return
		case err != nil:
			s.refuseOIDC(w, r, err)
			return
		}
		userID = u.ID
	}
	s.finishOIDC(w, r, in, userID)
}

type oidcSignIn struct {
	Provider string          `json:"provider"`
	Issuer   string          `json:"issuer"`
	Subject  string          `json:"subject"`
	Claim    string          `json:"claim"`
	Claims   map[string]any  `json:"claims"`
	Info     kernel.AuthInfo `json:"info"`
	Groups   []string        `json:"groups,omitempty"`
	SID      string          `json:"sid,omitempty"`
	IDToken  string          `json:"id_token,omitempty"`
	Next     string          `json:"next"`
}

var (
	errNotAdmitted      = errors.New("web: the provider's account is not allowed to be created here")
	errAwaitingApproval = errors.New("web: the account waits for an administrator to approve it")
)

type notConfirmed struct{ provider string }

func (notConfirmed) Error() string { return "web: the provider did not confirm a fresh sign-in" }

func (s *Server) refuseOIDC(w http.ResponseWriter, r *http.Request, err error) {
	t := s.texts(r)
	msg := ""
	var stale notConfirmed
	switch {
	case errors.As(err, &stale):
		observe.Log(r.Context()).Warn("web: asked for a fresh sign-in, the provider sent no auth_time or an old one", "provider", stale.provider)
		msg = t.Get("not_confirmed", "provider", stale.provider)
	case errors.Is(err, identity.ErrUserGone):
		msg = t.Get("disabled")
	case errors.Is(err, errNotAdmitted):
		msg = t.Get("oidc_not_allowed")
	case errors.Is(err, errAwaitingApproval):
		msg = t.Get("awaiting_approval")
	default:
		s.unavailable(w, r, t, err)
		return
	}
	s.render(w, r, http.StatusForbidden, view{T: t, Title: t.Get("title_login"), Error: msg})
}

func (s *Server) finishOIDC(w http.ResponseWriter, r *http.Request, in oidcSignIn, userID string) {
	if err := s.startOIDC(w, r, in, userID); err != nil {
		s.unavailable(w, r, s.texts(r), err)
		return
	}
	http.Redirect(w, r, LocalPath(in.Next), http.StatusFound)
}

func (s *Server) startOIDC(w http.ResponseWriter, r *http.Request, in oidcSignIn, userID string) error {
	if err := s.syncClaimTeams(r.Context(), userID, in.Issuer, in.Groups); err != nil {
		return err
	}
	s.signedIn(r, userID)
	secret, err := s.startSession(r, identity.Session{
		Principal: kernel.Principal{Kind: kernel.User, ID: userID},
		Info:      in.Info,
		Groups:    in.Groups,
		Subject:   sessionSubject(in.Issuer, in.Subject),
		SID:       sessionSubject(in.Issuer, in.SID),
		IDToken:   in.IDToken,
		IP:        s.opts.ClientIP.Of(r),
		UserAgent: r.UserAgent(),
	})
	if err != nil {
		return err
	}
	s.opts.Cookies.Set(w, r, secret)
	s.emit(r, identity.EventSignInSucceeded, userID, map[string]any{"amr": in.Info.Amr, "source": oidcSource + in.Issuer})
	return nil
}

func (p *provider) authInfo(info kernel.AuthInfo, appACR string) kernel.AuthInfo {
	accepted := p.cfg.MFA
	if len(accepted.ACR) == 0 && len(accepted.AMR) == 0 {
		return info
	}
	met := info.Acr != "" && slices.Contains(accepted.ACR, info.Acr) || slices.ContainsFunc(info.Amr, func(m string) bool { return slices.Contains(accepted.AMR, m) })
	info.Amr = slices.DeleteFunc(slices.Clone(info.Amr), func(m string) bool { return m == appACR })
	switch {
	case met:
		info.Acr = appACR
	case info.Acr == appACR:
		info.Acr = ""
	}
	return info
}

func (p *provider) admits(claims map[string]any) error {
	a := p.cfg.Admit
	if len(a.AllowedGroups) > 0 && !slices.ContainsFunc(oidc.ClaimStrings(claims, p.cfg.GroupsClaim), func(g string) bool { return slices.Contains(a.AllowedGroups, g) }) {
		return errNotAdmitted
	}
	if len(a.AllowedDomains) > 0 {
		email, ok := p.verifiedEmail(claims)
		_, domain, _ := strings.Cut(strings.ToLower(email), "@")
		if !ok || !slices.Contains(a.AllowedDomains, domain) {
			return errNotAdmitted
		}
	}
	return nil
}

func (p *provider) verifiedEmail(claims map[string]any) (string, bool) {
	email := claimString(claims, "email")
	verified, said := emailVerified(claims)
	if !verified && (said || !p.cfg.Admit.EmailTrusted) {
		return "", false
	}
	return email, strings.Count(email, "@") == 1
}

func emailVerified(claims map[string]any) (verified, said bool) {
	switch v := claims["email_verified"].(type) {
	case nil:
		return false, false
	case bool:
		return v, true
	case string:
		verified, err := strconv.ParseBool(strings.ToLower(v))
		return verified && err == nil, true
	}
	return false, true
}

func sessionSubject(issuer, sub string) string {
	if sub == "" {
		return ""
	}
	return issuer + " " + sub
}

func (s *Server) syncClaimTeams(ctx context.Context, userID, issuer string, groups []string) error {
	st, _ := s.attached()
	if st.Teams == nil || s.directory() == nil {
		return nil
	}
	claim := identity.ClaimGroups{Issuer: issuer, Groups: groups, AdoptUntagged: len(s.providers) == 1}
	if err := st.Teams.SyncClaimTeams(ctx, userID, claim); err != nil {
		return fmt.Errorf("web: sync the teams of the groups claim: %w", err)
	}
	if s.opts.Changed != nil {
		s.opts.Changed()
	}
	return nil
}

func (s *Server) accountFor(ctx context.Context, dir identity.AccountStore, p *provider, in oidcSignIn, separate bool) (identity.User, error) {
	source, sub, claim := oidcSource+in.Issuer, in.Subject, in.Claim
	u, err := dir.BySource(ctx, source, sub)
	if err == nil {
		return s.admitKnown(ctx, u, source, in.Claims)
	}
	if !errors.Is(err, identity.ErrNoUser) {
		return identity.User{}, err
	}
	if _, err := dir.Tombstone(ctx, source, sub); err == nil {
		return identity.User{}, identity.ErrUserGone
	} else if !errors.Is(err, identity.ErrNoTombstone) {
		return identity.User{}, err
	}
	if err := p.admits(in.Claims); err != nil {
		return identity.User{}, err
	}
	if !separate {
		if offer, ok, err := s.localNamesake(ctx, dir, p, in); err != nil || ok {
			if err == nil {
				err = offer
			}
			return identity.User{}, err
		}
	}
	acc := s.Accounts()
	for _, login := range []string{claim, claim + " (" + p.cfg.Label + ")", claim + " " + identity.NewID()[:8]} {
		u, err = acc.Create(ctx, withClaims(identity.User{Login: login, Source: source, Disabled: p.cfg.Admit.Approval, Pending: p.cfg.Admit.Approval}, in.Claims), "", nil)
		if !errors.Is(err, identity.ErrLoginTaken) {
			break
		}
	}
	if err != nil {
		return identity.User{}, err
	}
	if err := dir.Link(ctx, u.ID, source, sub); err != nil {
		_ = dir.Delete(ctx, u.ID)
		if !errors.Is(err, identity.ErrSourceTaken) {
			return identity.User{}, err
		}
		if u, err = dir.BySource(ctx, source, sub); err != nil {
			return identity.User{}, err
		}
		return s.admitKnown(ctx, u, source, in.Claims)
	}
	if u.Disabled {
		return identity.User{}, errAwaitingApproval
	}
	return u, nil
}

func (s *Server) admitKnown(ctx context.Context, u identity.User, source string, claims map[string]any) (identity.User, error) {
	switch {
	case u.Disabled && u.Pending:
		return identity.User{}, errAwaitingApproval
	case u.Disabled || u.Expired(s.now()) || u.Kind == identity.Service:
		return identity.User{}, identity.ErrUserGone
	}
	return s.syncProfile(ctx, u, source, claims)
}

func (s *Server) logoutPage(w http.ResponseWriter, r *http.Request) {
	t := s.texts(r)
	s.render(w, r, http.StatusOK, view{T: t, Title: t.Get("title_logout"), Action: s.Path("/logout"), Submit: t.Get("sign_out"),
		Fields: []field{{Name: "everywhere", Type: "checkbox", Label: t.Get("sign_out_everywhere"), Value: "1"}}})
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if !SameOrigin(r) {
		http.Error(w, "sign-out must come from this site", http.StatusForbidden)
		return
	}
	id := s.opts.Cookies.Of(r)
	sess, err := s.opts.Sessions.Get(r.Context(), id)
	live := err == nil
	switch {
	case live && r.PostFormValue("everywhere") == "1":
		var n int
		if n, err = s.opts.Sessions.EndSubject(r.Context(), sess.Principal); err == nil {
			s.emit(r, identity.EventSessionRevoked, sess.Principal.ID, map[string]any{"reason": "logout_everywhere", "count": n})
		}
	case err == nil || errors.Is(err, identity.ErrNoSession):
		err = s.opts.Sessions.Drop(r.Context(), id)
	}
	if err != nil {
		http.Error(w, "sign-out is unavailable", http.StatusInternalServerError)
		return
	}
	s.opts.Cookies.Clear(w, r)
	p := s.issuerOf(sess)
	var c *oauth.Client
	if p != nil && live && sess.Subject != "" {
		ctx, cancel := context.WithTimeout(r.Context(), discoverTimeout)
		defer cancel()
		if c, err = p.oauthClient(ctx); err != nil {
			observe.Log(r.Context()).Warn("web: the provider could not be reached, so sign-out ended only this app's session", "provider", p.cfg.Name, "err", err)
		}
	}
	if !live || sess.Subject == "" || c == nil || c.Provider.EndSessionURL == "" {
		if s.Local() {
			http.Redirect(w, r, s.Path("/login"), http.StatusSeeOther)
			return
		}
		s.renderSignedOut(w, r, "/", false)
		return
	}
	q := url.Values{"post_logout_redirect_uri": {origin(r) + "/"}, "client_id": {p.cfg.ClientID}}
	if sess.IDToken != "" {
		q.Set("id_token_hint", sess.IDToken)
	}
	s.renderSignedOut(w, r, withQuery(c.Provider.EndSessionURL, q), true)
}

const discoverTimeout = 5 * time.Second

func withQuery(raw string, add url.Values) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw + "?" + add.Encode()
	}
	q := u.Query()
	for k, v := range add {
		q[k] = v
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func (s *Server) renderSignedOut(w http.ResponseWriter, r *http.Request, to string, now bool) {
	if now {
		w.Header().Set("Refresh", "0; url="+to)
	}
	t := s.texts(r)
	s.render(w, r, http.StatusOK, view{T: t, Title: t.Get("title_logout"), Intro: t.Get("signed_out"), Continue: &button{Label: t.Get("continue"), URL: to}})
}

func (s *Server) sessionProvider(r *http.Request) *provider {
	sess, err := s.opts.Sessions.Get(r.Context(), s.opts.Cookies.Of(r))
	if err != nil {
		return nil
	}
	return s.issuerOf(sess)
}

func (s *Server) issuerOf(sess identity.Session) *provider {
	if len(s.providers) == 1 {
		return s.providers[0]
	}
	if issuer, _, ok := strings.Cut(sess.Subject, " "); ok {
		for _, p := range s.providers {
			if p.cfg.Issuer == issuer {
				return p
			}
			if c, _ := p.ready(); c != nil && c.Provider.Issuer == issuer {
				return p
			}
		}
	}
	parts := strings.Split(sess.IDToken, ".")
	if len(parts) != 3 {
		return nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil
	}
	var claims struct {
		Iss string `json:"iss"`
	}
	if json.Unmarshal(raw, &claims) != nil {
		return nil
	}
	for _, p := range s.providers {
		if c, _ := p.ready(); c != nil && c.Provider.Issuer == claims.Iss {
			return p
		}
	}
	return nil
}

func (s *Server) backchannel(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if len(s.providers) == 0 {
		http.NotFound(w, r)
		return
	}
	raw := r.PostFormValue("logout_token")
	if raw == "" {
		http.Error(w, "no logout_token", http.StatusBadRequest)
		return
	}
	if !logoutTyped(raw) {
		http.Error(w, "the logout token's typ is not "+logoutTyp+" or JWT", http.StatusBadRequest)
		return
	}
	reached := false
	for _, p := range s.providers {
		if _, err := p.oauthClient(r.Context()); err != nil {
			continue
		}
		reached = true
		c, verifier := p.ready()
		ctx, err := verifier.Authenticate(r.Context(), kernel.Call{Header: http.Header{"Authorization": {"Bearer " + raw}}})
		if err != nil {
			continue
		}
		id, _ := oidc.IdentityFrom(ctx)
		s.endBackchannel(w, r, c.Provider.Issuer, id)
		return
	}
	if !reached {
		http.Error(w, "the sign-in provider cannot be reached", http.StatusBadGateway)
		return
	}
	http.Error(w, "the logout token does not verify", http.StatusBadRequest)
}

func (s *Server) endBackchannel(w http.ResponseWriter, r *http.Request, issuer string, id oidc.Identity) {
	events, _ := id.Claims["events"].(map[string]any)
	sid, jti := claimString(id.Claims, "sid"), claimString(id.Claims, "jti")
	_, issued := id.Claims["iat"].(float64)
	exp, _ := id.Claims.GetExpirationTime()
	switch _, logout := events[backchannelURI]; {
	case !logout || id.Claims["nonce"] != nil:
		http.Error(w, "not a back-channel logout token", http.StatusBadRequest)
		return
	case !issued:
		http.Error(w, "the logout token has no iat", http.StatusBadRequest)
		return
	case jti == "" || exp == nil:
		http.Error(w, "the logout token has no jti or no exp", http.StatusBadRequest)
		return
	case id.Subject == "" && sid == "":
		http.Error(w, "the logout token names neither a sub nor a sid", http.StatusBadRequest)
		return
	}
	key := pendingKey(sha256.Sum256([]byte(issuer + " " + jti)))
	_, err := s.pendingStore().Get(r.Context(), kindLogoutJTI, key, s.now())
	switch {
	case err == nil:
		http.Error(w, "the logout token was already used", http.StatusBadRequest)
		return
	case !errors.Is(err, identity.ErrNoPending):
		http.Error(w, "the logout token could not be checked for replay", http.StatusInternalServerError)
		return
	}
	if sid != "" {
		var n int
		n, err = s.opts.Sessions.EndOIDCSession(r.Context(), sessionSubject(issuer, sid))
		if err == nil && n == 0 {
			_, err = s.opts.Sessions.EndOIDCSubjectWithoutSID(r.Context(), sessionSubject(issuer, id.Subject))
		}
	} else {
		_, err = s.opts.Sessions.EndOIDCSubject(r.Context(), sessionSubject(issuer, id.Subject))
	}
	if err != nil {
		http.Error(w, "the sessions could not be ended", http.StatusInternalServerError)
		return
	}
	mark := identity.Pending{Kind: kindLogoutJTI, Key: key, Value: []byte("1"), Expires: exp.Add(time.Minute), Evict: true}
	if err := s.pendingStore().Put(r.Context(), mark); err != nil {
		http.Error(w, "the logout token could not be recorded against replay", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func logoutTyped(raw string) bool {
	head, _, ok := strings.Cut(raw, ".")
	if !ok {
		return false
	}
	b, err := base64.RawURLEncoding.DecodeString(head)
	if err != nil {
		return false
	}
	var h struct {
		Typ *string `json:"typ"`
	}
	if json.Unmarshal(b, &h) != nil {
		return false
	}
	if h.Typ == nil {
		return true
	}
	typ := strings.ToLower(*h.Typ)
	return typ == logoutTyp || typ == "application/"+logoutTyp || typ == "jwt"
}

func claimString(claims map[string]any, name string) string {
	v, _ := claims[name].(string)
	return v
}
