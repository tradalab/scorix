package web

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/observe"
)

const (
	resetPath       = "/reset"
	forgotPath      = "/forgot"
	resetAccountKey = "reset:"
	reasonReset     = "reset"
)

func (s *Server) resetOn() bool { return s.magicOn() }

func (s *Server) renderForgot(w http.ResponseWriter, r *http.Request, status int, msg string) {
	t := s.texts(r)
	s.render(w, r, status, view{T: t, Title: t.Get("title_forgot"), Intro: t.Get("forgot_intro"), Error: msg,
		Action: s.Path(forgotPath), Submit: t.Get("forgot_send"),
		Fields: []field{{Name: "login", Type: "text", Label: t.Get("magic_login"), Auto: "username", Required: true, Focus: true}}})
}

func (s *Server) forgotPage(w http.ResponseWriter, r *http.Request) {
	if !s.resetOn() {
		http.NotFound(w, r)
		return
	}
	s.renderForgot(w, r, http.StatusOK, "")
}

func (s *Server) forgotSubmit(w http.ResponseWriter, r *http.Request) {
	if !s.resetOn() {
		http.NotFound(w, r)
		return
	}
	t := s.texts(r)
	if !s.formOK(r) {
		s.renderForgot(w, r, http.StatusForbidden, t.Get("expired_form"))
		return
	}
	ctx := r.Context()
	login := strings.TrimSpace(r.PostFormValue("login"))
	if login == "" {
		s.renderForgot(w, r, http.StatusBadRequest, t.Get("login_required"))
		return
	}
	th, ok := s.throttler()
	if !ok {
		s.unavailable(w, r, t, nil)
		return
	}
	keys := []string{identity.AccountKey(resetAccountKey + strings.ToLower(login)), s.ipKey(r)}
	wait, err := s.wait(ctx, th, keys...)
	if err != nil {
		s.unavailable(w, r, t, err)
		return
	}
	if wait > 0 {
		s.throttled(w, wait)
		s.renderForgot(w, r, http.StatusTooManyRequests, t.Get("throttled", "wait", t.wait(wait)))
		return
	}
	for _, k := range keys {
		if err := th.Fail(ctx, k); err != nil {
			s.unavailable(w, r, t, err)
			return
		}
	}
	s.detach(ctx, func(ctx context.Context) { s.sendReset(ctx, login, t) })
	s.render(w, r, http.StatusOK, view{T: t, Title: t.Get("title_forgot"), Intro: t.Get("forgot_sent", "minutes", strconv.Itoa(int(s.opts.Lifetimes.Or().Reset.Minutes()))),
		Links: []button{{Label: t.Get("back_to_sign_in"), URL: s.Path("/login")}}})
}

func (s *Server) sendReset(ctx context.Context, login string, t texts) {
	u, to, err := s.magicUser(ctx, login)
	if err != nil {
		observe.Log(ctx).Warn("web: a password reset link was not sent", "err", err)
		return
	}
	if u.ID == "" {
		return
	}
	dir := s.directory()
	if _, err := dir.Password(ctx, u.ID); err != nil {
		return
	}
	token, err := newToken()
	if err != nil {
		return
	}
	if err := dir.PutReset(ctx, identity.PasswordReset{TokenHash: sha256.Sum256([]byte(token)), UserID: u.ID, Expires: s.now().Add(s.opts.Lifetimes.Or().Reset)}); err != nil {
		observe.Log(ctx).Warn("web: a password reset link was not stored", "user", u.ID, "err", err)
		return
	}
	if lang, ok := s.catalog.best(u.Locale); ok {
		t = s.catalog.texts(lang)
	}
	link := strings.TrimRight(s.opts.Origin, "/") + s.Path(resetPath) + "#" + token
	minutes := strconv.Itoa(int(s.opts.Lifetimes.Or().Reset.Minutes()))
	data := map[string]any{"link": link, "minutes": minutes}
	s.mail(ctx, MailPasswordReset, u, to, t.lang, data, t.Get("reset_subject"), t.Get("reset_body", "link", link, "minutes", minutes))
}

func (s *Server) renderReset(w http.ResponseWriter, r *http.Request, status int, msg string) {
	t := s.texts(r)
	s.render(w, r, status, view{T: t, Title: t.Get("title_reset"), Intro: t.Get("reset_intro"), Error: msg,
		Action: s.Path(resetPath), Submit: t.Get("save"), Fields: newPasswordFields(t, s.minLen(r.Context(), "")), Hint: passwordHint(t, s.minLen(r.Context(), "")), Token: true})
}

func (s *Server) resetGone(w http.ResponseWriter, r *http.Request) {
	t := s.texts(r)
	s.render(w, r, http.StatusForbidden, view{T: t, Title: t.Get("title_reset"), Error: t.Get("reset_gone"),
		Links: []button{{Label: t.Get("forgot_offer"), URL: s.Path(forgotPath)}}})
}

func (s *Server) resetPage(w http.ResponseWriter, r *http.Request) {
	if !s.resetOn() {
		http.NotFound(w, r)
		return
	}
	s.renderReset(w, r, http.StatusOK, "")
}

func (s *Server) resetSubmit(w http.ResponseWriter, r *http.Request) {
	if !s.resetOn() {
		http.NotFound(w, r)
		return
	}
	t := s.texts(r)
	if !s.formOK(r) {
		s.renderReset(w, r, http.StatusForbidden, t.Get("expired_form"))
		return
	}
	ctx := r.Context()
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
		s.renderReset(w, r, http.StatusTooManyRequests, t.Get("throttled", "wait", t.wait(wait)))
		return
	}
	pw := r.PostFormValue("password")
	if pw != r.PostFormValue("repeat") {
		s.renderReset(w, r, http.StatusBadRequest, t.Get("mismatch"))
		return
	}
	dir := s.directory()
	rs, err := dir.ConsumeReset(ctx, sha256.Sum256([]byte(r.PostFormValue("token"))), s.now())
	if errors.Is(err, identity.ErrNoReset) {
		if ferr := th.Fail(ctx, s.ipKey(r)); ferr != nil {
			s.unavailable(w, r, t, ferr)
			return
		}
		s.resetGone(w, r)
		return
	}
	if err != nil {
		s.unavailable(w, r, t, err)
		return
	}
	u, err := dir.Get(ctx, rs.UserID)
	switch {
	case errors.Is(err, identity.ErrNoUser), err == nil && !s.magicAllowed(u):
		s.resetGone(w, r)
		return
	case err != nil:
		s.unavailable(w, r, t, err)
		return
	}
	acc := s.Accounts()
	u, err = acc.SetPassword(ctx, u, pw, false, "")
	if msg := s.passwordError(t, err, s.minLen(ctx, rs.UserID)); msg != "" {
		rs.Used = time.Time{}
		if perr := dir.PutReset(ctx, rs); perr != nil {
			s.unavailable(w, r, t, perr)
			return
		}
		s.renderReset(w, r, http.StatusBadRequest, msg)
		return
	}
	if err != nil {
		s.unavailable(w, r, t, err)
		return
	}
	if _, err := acc.RevokeTokens(ctx, u, reasonReset); err != nil {
		logf(ctx, "web: the access tokens were not revoked after a password reset", "user", u.ID, "err", err)
	}
	if err := dir.DropResets(ctx, u.ID); err != nil {
		logf(ctx, "web: the other password reset links were not dropped", "user", u.ID, "err", err)
	}
	if err := th.Succeed(ctx, identity.AccountKey(u.Login)); err != nil {
		logf(ctx, "web: the sign-in throttle was not cleared", "user", u.ID, "err", err)
	}
	s.render(w, r, http.StatusOK, view{T: t, Title: t.Get("title_reset"), Intro: t.Get("reset_done"),
		Links: []button{{Label: t.Get("back_to_sign_in"), URL: s.Path("/login")}}})
}
