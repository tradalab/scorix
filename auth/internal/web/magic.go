package web

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/observe"
)

const (
	magicCodeLen     = 8
	magicAttempts    = 5
	magicSendTimeout = 30 * time.Second
	magicAccountKey  = "magic:"
	magicAlphabet    = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	amrMultiChannel  = "mca"
	magicListLimit   = 500
)

type magicRequest struct {
	userID   string
	stamp    string
	address  string
	code     string
	next     string
	expires  time.Time
	attempts int
	token    [32]byte
	browser  [32]byte
}

func (s *Server) magicOn() bool {
	return s.opts.Mailer != nil && s.opts.Origin != "" && s.opts.Local && s.directory() != nil
}

func newMagicCode() (string, error) {
	var raw [magicCodeLen]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	out := make([]byte, 0, magicCodeLen)
	for _, b := range raw {
		out = append(out, magicAlphabet[b&0x1f])
	}
	return string(out), nil
}

func normalizeMagicCode(code string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(code) {
		switch r {
		case ' ', '-':
		case 'O':
			b.WriteByte('0')
		case 'I', 'L':
			b.WriteByte('1')
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func (s *Server) renderMagic(w http.ResponseWriter, r *http.Request, status int, msg, next string) {
	t := s.texts(r)
	s.render(w, r, status, view{T: t, Title: t.Get("title_magic"), Intro: t.Get("magic_intro"), Error: msg, Next: next,
		Action: s.Path("/magic"), Submit: t.Get("magic_send"), Magic: true,
		Fields: []field{{Name: "login", Type: "text", Label: t.Get("magic_login"), Auto: "username", Required: true, Focus: true}}})
}

func (s *Server) renderMagicCode(w http.ResponseWriter, r *http.Request, status int, msg, next string) {
	t := s.texts(r)
	s.render(w, r, status, view{T: t, Title: t.Get("title_magic"), Intro: t.Get("magic_sent"), Error: msg, Next: next,
		Action: s.Path("/magic"), Submit: t.Get("sign_in"),
		Fields: []field{{Name: "code", Type: "text", Label: t.Get("magic_code"), Auto: "one-time-code", Required: true, Focus: true}}})
}

func (s *Server) magicGone(w http.ResponseWriter, r *http.Request, next string) {
	t := s.texts(r)
	s.render(w, r, http.StatusForbidden, view{T: t, Title: t.Get("title_magic"), Error: t.Get("magic_gone"),
		Links: []button{{Label: t.Get("magic_offer"), URL: s.Path("/magic?") + url.Values{"next": {LocalPath(next)}}.Encode()}}})
}

func (s *Server) magicPage(w http.ResponseWriter, r *http.Request) {
	if !s.magicOn() {
		http.NotFound(w, r)
		return
	}
	s.renderMagic(w, r, http.StatusOK, "", r.URL.Query().Get("next"))
}

func (s *Server) magicSubmit(w http.ResponseWriter, r *http.Request) {
	if !s.magicOn() {
		http.NotFound(w, r)
		return
	}
	t := s.texts(r)
	next := r.PostFormValue("next")
	if !s.formOK(r) {
		s.renderMagic(w, r, http.StatusForbidden, t.Get("expired_form"), next)
		return
	}
	switch {
	case r.PostFormValue("token") != "":
		s.magicLink(w, r, next)
	case r.PostFormValue("code") != "":
		s.magicCode(w, r, t, next)
	default:
		s.magicSend(w, r, t, next)
	}
}

func (s *Server) magicUser(ctx context.Context, login string) (identity.User, string, error) {
	dir := s.directory()
	u, err := dir.ByLogin(ctx, login)
	if errors.Is(err, identity.ErrNoUser) && strings.Contains(login, "@") {
		var list []identity.User
		if list, _, err = dir.List(ctx, identity.UserQuery{Prefix: login, Limit: magicListLimit}); err != nil {
			return identity.User{}, "", err
		}
		var match []identity.User
		for _, c := range list {
			if strings.EqualFold(c.Email, login) {
				match = append(match, c)
			}
		}
		if len(match) != 1 {
			return identity.User{}, "", nil
		}
		u = match[0]
	} else if errors.Is(err, identity.ErrNoUser) {
		return identity.User{}, "", nil
	} else if err != nil {
		return identity.User{}, "", err
	}
	to := mailAddress(u)
	if !s.magicAllowed(u) || to == "" {
		return identity.User{}, "", nil
	}
	return u, to, nil
}

func mailAddress(u identity.User) string {
	if u.Email == "" && strings.Contains(u.Login, "@") {
		return u.Login
	}
	return u.Email
}

func (s *Server) magicAllowed(u identity.User) bool {
	return !u.Disabled && !u.Expired(s.now()) && u.Kind != identity.Service && u.Source == sourceLocal &&
		(s.opts.LocalAllowed == nil || s.opts.LocalAllowed(u))
}

func (s *Server) magicSend(w http.ResponseWriter, r *http.Request, t texts, next string) {
	ctx := r.Context()
	login := strings.TrimSpace(r.PostFormValue("login"))
	if login == "" {
		s.renderMagic(w, r, http.StatusBadRequest, t.Get("login_required"), next)
		return
	}
	th, ok := s.throttler()
	if !ok {
		s.unavailable(w, r, t, nil)
		return
	}
	keys := []string{identity.AccountKey(magicAccountKey + strings.ToLower(login)), s.ipKey(r)}
	wait, err := s.wait(ctx, th, keys...)
	if err != nil {
		s.unavailable(w, r, t, err)
		return
	}
	if wait > 0 {
		s.throttled(w, wait)
		s.emit(r, identity.EventSignInThrottled, "", map[string]any{"login": login, "factor": "magic", "wait_s": int(wait.Seconds())})
		s.renderMagic(w, r, http.StatusTooManyRequests, t.Get("throttled", "wait", t.wait(wait)), next)
		return
	}
	for _, k := range keys {
		if err := th.Fail(ctx, k); err != nil {
			s.unavailable(w, r, t, err)
			return
		}
	}
	u, to, err := s.magicUser(ctx, login)
	if err != nil {
		s.unavailable(w, r, t, err)
		return
	}
	code, err := newMagicCode()
	if err != nil {
		s.unavailable(w, r, t, err)
		return
	}
	browser, err := newToken()
	if err != nil {
		s.unavailable(w, r, t, err)
		return
	}
	token, err := newToken()
	if err != nil {
		s.unavailable(w, r, t, err)
		return
	}
	req := &magicRequest{userID: u.ID, stamp: u.Stamp, address: magicHash(to), code: magicHash(code), next: LocalPath(next), expires: s.now().Add(s.opts.Lifetimes.Or().MagicLink),
		token: sha256.Sum256([]byte(token)), browser: sha256.Sum256([]byte(browser))}
	if err := s.keepMagic(ctx, req); err != nil {
		s.unavailable(w, r, t, err)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: s.cookie(r, magicCookie), Value: browser, Path: s.cookiePath(), HttpOnly: true, Secure: secure(r), SameSite: http.SameSiteStrictMode, MaxAge: int(s.opts.Lifetimes.Or().MagicLink.Seconds())})
	if u.ID != "" {
		link := strings.TrimRight(s.opts.Origin, "/") + s.Path("/magic#") + token
		shown := code[:magicCodeLen/2] + "-" + code[magicCodeLen/2:]
		minutes := strconv.Itoa(int(s.opts.Lifetimes.Or().MagicLink.Minutes()))
		text := t.Get("magic_body", "link", link, "code", shown, "minutes", minutes)
		data := map[string]any{"link": link, "code": shown, "minutes": minutes}
		s.detach(ctx, func(ctx context.Context) {
			s.mail(ctx, MailMagicLink, u, to, t.lang, data, t.Get("magic_subject"), text)
		})
	}
	s.renderMagicCode(w, r, http.StatusOK, "", next)
}

func (s *Server) mail(ctx context.Context, kind string, u identity.User, to, lang string, data map[string]any, subject, text string) {
	ctx, cancel := context.WithTimeout(ctx, magicSendTimeout)
	defer cancel()
	subject, text, ok := s.compose(ctx, kind, u, lang, data, subject, text)
	if !ok {
		return
	}
	if identity.CheckText(to) != nil || identity.CheckText(subject) != nil {
		observe.Log(ctx).Warn("web: an email was not sent: its address or subject holds a line break or another control character", "user", u.ID, "kind", kind)
		return
	}
	if err := s.opts.Mailer.Send(ctx, to, subject, text); err != nil {
		observe.Log(ctx).Warn("web: an email was not sent", "user", u.ID, "kind", kind, "err", err)
	}
}

func (s *Server) keepMagic(ctx context.Context, req *magicRequest) error {
	err := s.keepPending(ctx, kindMagic, pendingKey(req.browser), "", false, req.expires,
		magicWire{UserID: req.userID, Stamp: req.stamp, Address: req.address, Code: req.code, Next: req.next, Expires: req.expires, Token: pendingKey(req.token), Browser: pendingKey(req.browser)})
	if err != nil || req.userID == "" {
		return err
	}
	return s.keepPending(ctx, kindMagicLink, pendingKey(req.token), "", true, req.expires, pendingKey(req.browser))
}

func (s *Server) dropMagic(ctx context.Context, req *magicRequest) {
	s.dropPending(ctx, kindMagicLink, pendingKey(req.token))
	s.dropPending(ctx, kindMagic, pendingKey(req.browser))
}

func (s *Server) magicLink(w http.ResponseWriter, r *http.Request, next string) {
	sum := sha256.Sum256([]byte(r.PostFormValue("token")))
	req, ok := s.takeMagicLink(r.Context(), sum)
	if !ok || s.now().After(req.expires) {
		s.emit(r, identity.EventSignInFailed, "", map[string]any{"factor": "magic"})
		s.magicGone(w, r, next)
		return
	}
	s.magicSignIn(w, r, req)
}

func (s *Server) magicCode(w http.ResponseWriter, r *http.Request, t texts, next string) {
	ctx := r.Context()
	c, err := r.Cookie(s.cookie(r, magicCookie))
	if err != nil || c.Value == "" {
		s.magicGone(w, r, next)
		return
	}
	th, ok := s.throttler()
	if !ok {
		s.unavailable(w, r, t, nil)
		return
	}
	wait, err := s.wait(ctx, th, s.ipKey(r))
	if err != nil {
		s.unavailable(w, r, t, err)
		return
	}
	if wait > 0 {
		s.throttled(w, wait)
		s.renderMagicCode(w, r, http.StatusTooManyRequests, t.Get("throttled", "wait", t.wait(wait)), next)
		return
	}
	code := normalizeMagicCode(r.PostFormValue("code"))
	req, ok := s.loadMagic(ctx, sha256.Sum256([]byte(c.Value)), false)
	if !ok || s.now().After(req.expires) {
		if ok {
			s.dropMagic(ctx, req)
		}
		s.magicGone(w, r, next)
		return
	}
	right := subtle.ConstantTimeCompare([]byte(magicHash(code)), []byte(req.code)) == 1 && req.userID != ""
	attempts := 0
	if right {
		_, right = s.loadMagic(ctx, req.browser, true)
		s.dropPending(ctx, kindMagicLink, pendingKey(req.token))
		if !right {
			s.magicGone(w, r, next)
			return
		}
	} else if attempts = s.failMagic(ctx, req); attempts >= magicAttempts {
		s.dropMagic(ctx, req)
	}
	if !right {
		if err := th.Fail(ctx, s.ipKey(r)); err != nil {
			s.unavailable(w, r, t, err)
			return
		}
		s.emit(r, identity.EventSignInFailed, req.userID, map[string]any{"factor": "magic"})
		if attempts >= magicAttempts {
			s.magicGone(w, r, next)
			return
		}
		s.renderMagicCode(w, r, http.StatusUnauthorized, t.Get("wrong_code"), next)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: s.cookie(r, magicCookie), Path: s.cookiePath(), MaxAge: -1, HttpOnly: true, Secure: secure(r)})
	s.magicSignIn(w, r, req)
}

func (s *Server) magicSignIn(w http.ResponseWriter, r *http.Request, req *magicRequest) {
	u, err := s.directory().Get(r.Context(), req.userID)
	switch {
	case errors.Is(err, identity.ErrNoUser):
		s.magicGone(w, r, req.next)
		return
	case err != nil:
		s.unavailable(w, r, s.texts(r), err)
		return
	case !s.magicAllowed(u), u.Stamp != req.stamp, magicHash(mailAddress(u)) != req.address:
		s.magicGone(w, r, req.next)
		return
	}
	s.afterFirstFactor(w, r, u, arrival{next: req.next}, []string{amrMultiChannel})
}
