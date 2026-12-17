package web

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/observe"
)

const (
	kindOIDCLink = "oidc.link"
	linkCookie   = "link"
	linkPath     = "/link"
	linkNewPath  = "/link/new"
)

var errLinkTaken = errors.New("web: the provider sign-in was linked to another account meanwhile")

type linkOffer struct {
	user identity.User
	name string
}

func (linkOffer) Error() string {
	return "web: a local account of the same name exists; it links only after its password is proved"
}

type linkWire struct {
	In      oidcSignIn `json:"in"`
	UserID  string     `json:"user"`
	Name    string     `json:"name"`
	Expires time.Time  `json:"expires"`
}

func (s *Server) registerLink(mux *http.ServeMux) {
	mux.HandleFunc("GET "+s.Path(linkPath), s.linkPage)
	mux.HandleFunc("POST "+s.Path(linkPath), s.linkSubmit)
	mux.HandleFunc("GET "+s.Path(linkNewPath), s.linkNewPage)
	mux.HandleFunc("POST "+s.Path(linkNewPath), s.linkNewSubmit)
}

func (s *Server) localNamesake(ctx context.Context, dir identity.AccountStore, p *provider, in oidcSignIn) (linkOffer, bool, error) {
	if !s.opts.Local {
		return linkOffer{}, false, nil
	}
	names := []string{in.Claim}
	if email, ok := p.verifiedEmail(in.Claims); ok {
		names = append(names, email)
	}
	if v := claimString(in.Claims, "preferred_username"); v != "" {
		names = append(names, v)
	}
	for _, name := range names {
		u, err := dir.ByLogin(ctx, name)
		switch {
		case errors.Is(err, identity.ErrNoUser):
			continue
		case err != nil:
			return linkOffer{}, false, err
		}
		if u.Source == sourceLocal && u.Kind != identity.Service && !u.Disabled && !u.Expired(s.now()) {
			return linkOffer{user: u, name: name}, true, nil
		}
	}
	return linkOffer{}, false, nil
}

func (s *Server) offerLink(w http.ResponseWriter, r *http.Request, in oidcSignIn, offer linkOffer) {
	token, err := newToken()
	if err != nil {
		s.unavailable(w, r, s.texts(r), err)
		return
	}
	wire := linkWire{In: in, UserID: offer.user.ID, Name: offer.name, Expires: s.now().Add(pendingTimeout)}
	if err := s.keepPending(r.Context(), kindOIDCLink, pendingKey(sha256.Sum256([]byte(token))), s.opts.ClientIP.Of(r), true, wire.Expires, wire); err != nil {
		s.unavailable(w, r, s.texts(r), err)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: s.cookie(r, linkCookie), Value: token, Path: s.cookiePath(), HttpOnly: true, Secure: secure(r), SameSite: http.SameSiteLaxMode, MaxAge: int(pendingTimeout.Seconds())})
	http.Redirect(w, r, s.Path(linkPath), http.StatusSeeOther)
}

func (s *Server) pendingLink(r *http.Request, take bool) (linkWire, string, bool) {
	c, err := r.Cookie(s.cookie(r, linkCookie))
	if err != nil || c.Value == "" {
		return linkWire{}, "", false
	}
	key := pendingKey(sha256.Sum256([]byte(c.Value)))
	wire, _, ok := loadPending[linkWire](r.Context(), s, kindOIDCLink, key, take)
	if !ok || s.now().After(wire.Expires) {
		return linkWire{}, "", false
	}
	return wire, key, true
}

func (s *Server) endLink(w http.ResponseWriter, r *http.Request, key string) {
	s.dropPending(r.Context(), kindOIDCLink, key)
	http.SetCookie(w, &http.Cookie{Name: s.cookie(r, linkCookie), Path: s.cookiePath(), MaxAge: -1, HttpOnly: true, Secure: secure(r)})
}

func (s *Server) linkTarget(r *http.Request, wire linkWire) (identity.User, *provider, bool, error) {
	p := s.provider(wire.In.Provider)
	dir := s.directory()
	if p == nil || p.cfg.Name != wire.In.Provider || dir == nil {
		return identity.User{}, nil, false, nil
	}
	u, err := dir.Get(r.Context(), wire.UserID)
	if errors.Is(err, identity.ErrNoUser) {
		return identity.User{}, nil, false, nil
	}
	return u, p, err == nil, err
}

func (s *Server) renderLink(w http.ResponseWriter, r *http.Request, status int, msg, name string, p *provider) {
	t := s.texts(r)
	s.render(w, r, status, view{T: t, Title: t.Get("title_link"), Error: msg, Intro: t.Get("link_intro", "login", name, "provider", p.cfg.Label),
		Action: s.Path(linkPath), Submit: t.Get("link_submit"),
		Fields: []field{{Name: "password", Type: "password", Label: t.Get("password"), Auto: "current-password", Required: true, Focus: true}},
		Links:  []button{{Label: t.Get("link_new"), URL: s.Path(linkNewPath)}}})
}

func (s *Server) linkPage(w http.ResponseWriter, r *http.Request) {
	wire, _, ok := s.pendingLink(r, false)
	_, p, found, err := s.linkTarget(r, wire)
	switch {
	case !ok || err == nil && !found:
		s.renderLogin(w, r, http.StatusBadRequest, s.texts(r).Get("pending_gone"), "")
	case err != nil:
		s.unavailable(w, r, s.texts(r), err)
	default:
		s.renderLink(w, r, http.StatusOK, "", wire.Name, p)
	}
}

func (s *Server) linkSubmit(w http.ResponseWriter, r *http.Request) {
	t := s.texts(r)
	wire, key, ok := s.pendingLink(r, false)
	u, p, found, err := s.linkTarget(r, wire)
	switch {
	case !ok || err == nil && !found:
		s.renderLogin(w, r, http.StatusBadRequest, t.Get("pending_gone"), "")
		return
	case err != nil:
		s.unavailable(w, r, t, err)
		return
	}
	again := func(status int, msg string) { s.renderLink(w, r, status, msg, wire.Name, p) }
	if !s.formOK(r) {
		again(http.StatusForbidden, t.Get("expired_form"))
		return
	}
	got, ok := s.provePassword(w, r, u.Login, map[string]any{"factor": "link"}, again)
	if !ok {
		return
	}
	if got.ID != u.ID {
		again(http.StatusUnauthorized, t.Get("wrong"))
		return
	}
	if _, _, ok := s.pendingLink(r, true); !ok {
		s.renderLogin(w, r, http.StatusBadRequest, t.Get("pending_gone"), "")
		return
	}
	s.endLink(w, r, key)
	s.afterPassword(w, r, got, arrival{next: wire.In.Next, link: &wire.In})
}

func (s *Server) linkSignIn(w http.ResponseWriter, r *http.Request, u identity.User, proved kernel.AuthInfo, in oidcSignIn) error {
	dir := s.directory()
	if dir == nil {
		return errors.New("web: no user directory to link a provider sign-in in")
	}
	ctx, source := r.Context(), oidcSource+in.Issuer
	err := s.Accounts().Link(ctx, u, source, in.Subject, false)
	switch {
	case err == nil:
		observe.Log(ctx).Info("web: a provider sign-in was linked to a local account after its password was proved", "user", u.ID, "provider", in.Provider)
		s.emit(r, identity.EventUserUpdated, u.ID, map[string]any{"linked": source, "subject": in.Subject})
		s.notify(ctx, u, changedLink)
	case errors.Is(err, identity.ErrSourceTaken):
		if owner, oerr := dir.BySource(ctx, source, in.Subject); oerr != nil || owner.ID != u.ID {
			return errLinkTaken
		}
	default:
		return err
	}
	for _, m := range proved.Amr {
		if !slices.Contains(in.Info.Amr, m) {
			in.Info.Amr = append(in.Info.Amr, m)
		}
	}
	in.Info.AuthTime = proved.AuthTime
	if proved.Acr != "" {
		in.Info.Acr = proved.Acr
	}
	return s.startOIDC(w, r, in, u.ID)
}

func (s *Server) linkNewPage(w http.ResponseWriter, r *http.Request) {
	t := s.texts(r)
	wire, _, ok := s.pendingLink(r, false)
	_, p, found, err := s.linkTarget(r, wire)
	switch {
	case !ok || err == nil && !found:
		s.renderLogin(w, r, http.StatusBadRequest, t.Get("pending_gone"), "")
	case err != nil:
		s.unavailable(w, r, t, err)
	default:
		s.render(w, r, http.StatusOK, view{T: t, Title: t.Get("title_link"), Intro: t.Get("link_new_intro", "provider", p.cfg.Label, "login", wire.Name),
			Action: s.Path(linkNewPath), Submit: t.Get("link_new"), Links: []button{{Label: t.Get("link_submit"), URL: s.Path(linkPath)}}})
	}
}

func (s *Server) linkNewSubmit(w http.ResponseWriter, r *http.Request) {
	t := s.texts(r)
	if !s.formOK(r) {
		s.renderLogin(w, r, http.StatusForbidden, t.Get("expired_form"), "")
		return
	}
	wire, key, ok := s.pendingLink(r, true)
	_, p, found, err := s.linkTarget(r, wire)
	switch {
	case !ok || err == nil && !found:
		s.renderLogin(w, r, http.StatusBadRequest, t.Get("pending_gone"), "")
		return
	case err != nil:
		s.unavailable(w, r, t, err)
		return
	}
	s.endLink(w, r, key)
	u, err := s.accountFor(r.Context(), s.directory(), p, wire.In, true)
	if err != nil {
		s.refuseOIDC(w, r, err)
		return
	}
	s.finishOIDC(w, r, wire.In, u.ID)
}
