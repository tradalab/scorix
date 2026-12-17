package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/observe"
)

const (
	ceremonyLifetime = 5 * time.Minute
	recentSignIn     = 5 * time.Minute
	amrHardwareKey   = "hwk"
	amrSoftwareKey   = "swk"
	amrUserPresence  = "user"
	passkeyLabelMax  = 64
	registerPath     = "/passkey/register"
)

const (
	ceremonyLogin      = "login"
	ceremonySecond     = "second"
	ceremonyRegister   = "register"
	ceremonyConfirm    = "confirm"
	confirmPasskeyPath = "/confirm/passkey"
)

var (
	// ErrPasskeysOff is a passkey ceremony asked of a Server without passkeys attached.
	ErrPasskeysOff = errors.New("web: passkeys are off; set SCORIX_WEB_PASSKEYS=1 with SCORIX_WEB_LOCAL=1 and a public origin")
	// ErrNoCeremony is a passkey response with no ceremony of this session or browser in flight,
	// or one older than 5 minutes; every ceremony is answered once.
	ErrNoCeremony = errors.New("web: no passkey ceremony is pending; begin again")
	// ErrNotRecent is a passkey registration or an authenticator enrolment by a session that
	// signed in more than 5 minutes ago.
	ErrNotRecent = errors.New("web: confirm it is you first: the sign-in is older than 5 minutes")
)

type ceremony struct {
	kind    string
	userID  string
	state   []byte
	ip      string
	expires time.Time
}

//go:embed page.js
var pageJS []byte

func (s *Server) pageScript(w http.ResponseWriter, _ *http.Request) {
	h := w.Header()
	h.Set("Content-Type", "text/javascript; charset=utf-8")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(pageJS)
}

// AttachPasskeys turns on passkeys over the passkey store of the attached stores; rp checks the
// WebAuthn responses. Passkeys stay off for htpasswd users and without SCORIX_WEB_LOCAL.
func (s *Server) AttachPasskeys(rp identity.WebAuthn) {
	s.mu.Lock()
	s.rp = rp
	s.mu.Unlock()
}

func (s *Server) passkeyParts() (identity.WebAuthn, identity.PasskeyStore, bool) {
	s.mu.RLock()
	rp, st := s.rp, s.extra.Passkeys
	s.mu.RUnlock()
	return rp, st, rp != nil && st != nil && s.opts.Local && s.directory() != nil
}

// Passkeys reports whether passkeys sign people in.
func (s *Server) Passkeys() bool {
	_, _, ok := s.passkeyParts()
	return ok
}

func (s *Server) hasPasskeys(ctx context.Context, userID string) (bool, error) {
	_, st, ok := s.passkeyParts()
	if !ok {
		return false, nil
	}
	have, err := st.List(ctx, userID)
	return len(have) > 0, err
}

func (s *Server) passkeyButton(t texts, mode string) *passkeyUI {
	ui := &passkeyUI{Label: t.Get("passkey_sign_in"), Begin: s.Path("/passkey/begin"), Finish: s.Path("/passkey/finish"),
		Unsupported: t.Get("passkey_unsupported"), Cancelled: t.Get("passkey_cancelled")}
	switch mode {
	case ceremonyRegister:
		ui.Label, ui.Begin, ui.Finish = t.Get("passkey_add"), s.Path(registerPath+"/begin"), s.Path(registerPath+"/finish")
		ui.Named, ui.NameLabel = true, t.Get("passkey_label")
	case ceremonyConfirm:
		ui.Label, ui.Begin, ui.Finish = t.Get("passkey_confirm"), s.Path(confirmPasskeyPath+"/begin"), s.Path(confirmPasskeyPath+"/finish")
	}
	return ui
}

func (s *Server) reply(w http.ResponseWriter, status int, v any) {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

type replyError struct {
	Error string `json:"error"`
}

type replyNext struct {
	Next string `json:"next"`
}

func (s *Server) keep(ctx context.Context, key [32]byte, c ceremony) error {
	c.expires = s.now().Add(ceremonyLifetime)
	return s.keepPending(ctx, kindPasskey, pendingKey(key), c.ip, true, c.expires, c)
}

func (s *Server) take(ctx context.Context, key [32]byte, kinds ...string) (ceremony, bool) {
	c, _, ok := loadPending[ceremony](ctx, s, kindPasskey, pendingKey(key), true)
	if !ok || s.now().After(c.expires) {
		return ceremony{}, false
	}
	for _, k := range kinds {
		if c.kind == k {
			return c, true
		}
	}
	return ceremony{}, false
}

func registerKey(userID, handle string) [32]byte {
	return sha256.Sum256([]byte(ceremonyRegister + "\x00" + userID + "\x00" + handle))
}

func confirmKey(userID, handle string) [32]byte {
	return sha256.Sum256([]byte(ceremonyConfirm + "\x00" + userID + "\x00" + handle))
}

func (s *Server) passkeyStepPage(w http.ResponseWriter, r *http.Request) {
	t := s.texts(r)
	if _, _, ok := s.pendingAt(r, stepPasskey); !ok {
		s.renderLogin(w, r, http.StatusOK, t.Get("pending_gone"), "")
		return
	}
	s.render(w, r, http.StatusOK, view{T: t, Title: t.Get("title_mfa"), Intro: t.Get("passkey_second_intro"), Passkey: s.passkeyButton(t, ceremonySecond)})
}

func (s *Server) passkeyBegin(w http.ResponseWriter, r *http.Request) {
	t := s.texts(r)
	rp, st, ok := s.passkeyParts()
	switch {
	case !ok:
		http.NotFound(w, r)
		return
	case !s.formOK(r):
		s.reply(w, http.StatusForbidden, replyError{t.Get("expired_form")})
		return
	}
	ctx := r.Context()
	if s.passkeyThrottled(w, r, t) {
		return
	}
	c := ceremony{kind: ceremonyLogin, ip: s.opts.ClientIP.Of(r)}
	var have []identity.Passkey
	if _, p, ok := s.pending(r); ok && (p.step == stepMFA || p.step == stepPasskey) {
		var err error
		if have, err = st.List(ctx, p.userID); err != nil {
			s.passkeyUnavailable(w, r, t, err)
			return
		}
		c.kind, c.userID = ceremonySecond, p.userID
	}
	options, state, err := rp.BeginLogin(c.userID, have)
	if err != nil {
		s.passkeyUnavailable(w, r, t, err)
		return
	}
	token, err := newToken()
	if err != nil {
		s.passkeyUnavailable(w, r, t, err)
		return
	}
	c.state = state
	if err := s.keep(ctx, sha256.Sum256([]byte(token)), c); err != nil {
		s.passkeyUnavailable(w, r, t, err)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: s.cookie(r, passkeyCookie), Value: token, Path: s.cookiePath(), HttpOnly: true, Secure: secure(r), SameSite: http.SameSiteStrictMode, MaxAge: int(ceremonyLifetime.Seconds())})
	s.reply(w, http.StatusOK, json.RawMessage(options))
}

func (s *Server) passkeyThrottled(w http.ResponseWriter, r *http.Request, t texts) bool {
	th, ok := s.throttler()
	if !ok {
		s.passkeyUnavailable(w, r, t, errors.New("web: no credential store to throttle passkey sign-ins with"))
		return true
	}
	wait, err := s.wait(r.Context(), th, s.ipKey(r))
	switch {
	case err != nil:
		s.passkeyUnavailable(w, r, t, err)
		return true
	case wait > 0:
		s.throttled(w, wait)
		s.emit(r, identity.EventSignInThrottled, "", map[string]any{"factor": "passkey", "wait_s": int(wait.Seconds())})
		s.reply(w, http.StatusTooManyRequests, replyError{t.Get("throttled", "wait", t.wait(wait))})
		return true
	}
	return false
}

func (s *Server) passkeyUnavailable(w http.ResponseWriter, r *http.Request, t texts, err error) {
	logf(r.Context(), "web: passkey sign-in is unavailable", "err", err)
	s.reply(w, http.StatusServiceUnavailable, replyError{t.Get("unavailable")})
}

func (s *Server) passkeyOwner(ctx context.Context, credentialID, handle []byte) (identity.User, []identity.Passkey, error) {
	_, st, _ := s.passkeyParts()
	p, err := st.ByCredentialID(ctx, credentialID)
	if err != nil {
		return identity.User{}, nil, err
	}
	if len(handle) > 0 && !bytes.Equal(handle, []byte(p.UserID)) {
		return identity.User{}, nil, identity.ErrNoPasskey
	}
	u, err := s.directory().Get(ctx, p.UserID)
	if err != nil {
		return identity.User{}, nil, err
	}
	if u.Kind == identity.Service {
		return identity.User{}, nil, identity.ErrNoPasskey
	}
	have, err := st.List(ctx, u.ID)
	return u, have, err
}

func (s *Server) passkeyFinish(w http.ResponseWriter, r *http.Request) {
	t := s.texts(r)
	rp, st, ok := s.passkeyParts()
	switch {
	case !ok:
		http.NotFound(w, r)
		return
	case !s.formOK(r):
		s.reply(w, http.StatusForbidden, replyError{t.Get("expired_form")})
		return
	}
	cookie, err := r.Cookie(s.cookie(r, passkeyCookie))
	if err != nil || cookie.Value == "" {
		s.reply(w, http.StatusBadRequest, replyError{t.Get("pending_gone")})
		return
	}
	http.SetCookie(w, &http.Cookie{Name: s.cookie(r, passkeyCookie), Path: s.cookiePath(), MaxAge: -1, HttpOnly: true, Secure: secure(r)})
	c, ok := s.take(r.Context(), sha256.Sum256([]byte(cookie.Value)), ceremonyLogin, ceremonySecond)
	if !ok {
		s.reply(w, http.StatusBadRequest, replyError{t.Get("pending_gone")})
		return
	}
	if s.passkeyThrottled(w, r, t) {
		return
	}
	ctx := r.Context()
	var pendKey [32]byte
	var pend pendingLocal
	if c.kind == ceremonySecond {
		var ok bool
		if pendKey, pend, ok = s.pending(r); !ok || pend.userID != c.userID {
			s.reply(w, http.StatusBadRequest, replyError{t.Get("pending_gone")})
			return
		}
	}
	got, err := rp.FinishLogin(ctx, c.state, []byte(r.PostFormValue("response")), s.passkeyOwner)
	if err == nil && got.Cloned {
		err = identity.ErrSignCountStale
	}
	if err == nil {
		err = st.UpdateSignCount(ctx, got.Passkey.CredentialID, got.Passkey.SignCount, got.Passkey.BackupState, s.now())
	}
	if err == nil && (got.User.Disabled || (c.kind == ceremonySecond && got.User.ID != c.userID)) {
		err = identity.ErrPasskeyRefused
	}
	if err == nil && c.kind == ceremonyLogin && s.opts.LocalAllowed != nil && !s.opts.LocalAllowed(got.User) {
		err = identity.ErrPasskeyRefused
	}
	if s.passkeyRefused(w, r, t, err, c, got) {
		return
	}
	key := amrHardwareKey
	if got.Passkey.BackupEligible {
		key = amrSoftwareKey
	}
	amr := []string{key, amrUserPresence}
	next := r.PostFormValue("next")
	if c.kind == ceremonySecond {
		amr = pend.amr(key)
		if got.UserVerified {
			amr = append(amr, amrUserPresence)
		}
		next = pend.to.next
		s.endPending(w, r, pendKey)
	}
	if err := s.startSignIn(w, r, got.User, amr, pend.to.link); errors.Is(err, errLinkTaken) {
		s.reply(w, http.StatusConflict, replyError{t.Get("pending_gone")})
		return
	} else if err != nil {
		s.passkeyUnavailable(w, r, t, err)
		return
	}
	s.reply(w, http.StatusOK, replyNext{LocalPath(next)})
}

func (s *Server) passkeyRefused(w http.ResponseWriter, r *http.Request, t texts, err error, c ceremony, got identity.PasskeyAssertion) bool {
	if err == nil {
		return false
	}
	ctx := r.Context()
	cloned := errors.Is(err, identity.ErrSignCountStale)
	if !cloned && !errors.Is(err, identity.ErrPasskeyRefused) && !errors.Is(err, identity.ErrNoPasskey) && !errors.Is(err, identity.ErrNoUser) {
		s.passkeyUnavailable(w, r, t, err)
		return true
	}
	if th, ok := s.throttler(); ok {
		keys := []string{s.ipKey(r)}
		if c.kind == ceremonySecond || c.kind == ceremonyConfirm {
			keys = append(keys, identity.MFAKey(c.userID))
		}
		for _, k := range keys {
			if ferr := th.Fail(ctx, k); ferr != nil {
				s.passkeyUnavailable(w, r, t, ferr)
				return true
			}
		}
	}
	data := map[string]any{"factor": "passkey"}
	userID := c.userID
	if cloned {
		userID = got.User.ID
		data["reason"] = "passkey_cloned"
		data["credential"] = got.Passkey.CredentialID
		observe.Log(ctx).Warn("web: a passkey sign count went back; the authenticator may be cloned, so it is refused", "user", userID)
	} else {
		observe.Log(ctx).Info("web: passkey sign-in refused", "ip", s.opts.ClientIP.Of(r), "err", err)
	}
	s.emit(r, identity.EventSignInFailed, userID, data)
	s.reply(w, http.StatusUnauthorized, replyError{t.Get("passkey_failed")})
	return true
}

func (s *Server) recentSession(r *http.Request) (identity.Session, error) {
	sess, err := s.opts.Sessions.Get(r.Context(), s.opts.Cookies.Of(r))
	if err != nil {
		return identity.Session{}, err
	}
	if s.now().Sub(sess.Info.AuthTime) > recentSignIn {
		return sess, ErrNotRecent
	}
	return sess, nil
}

func (s *Server) registerPage(w http.ResponseWriter, r *http.Request) {
	t := s.texts(r)
	next := LocalPath(r.URL.Query().Get("next"))
	if !s.Passkeys() {
		http.NotFound(w, r)
		return
	}
	_, err := s.recentSession(r)
	switch {
	case errors.Is(err, identity.ErrNoSession):
		s.renderLogin(w, r, http.StatusOK, t.Get("not_signed_in"), s.Path(registerPath))
		return
	case errors.Is(err, ErrNotRecent):
		back := s.Path(registerPath) + "?" + url.Values{"next": {next}}.Encode()
		http.Redirect(w, r, s.Path("/confirm?")+url.Values{"next": {back}}.Encode(), http.StatusFound)
		return
	case err != nil:
		s.unavailable(w, r, t, err)
		return
	}
	s.render(w, r, http.StatusOK, view{T: t, Title: t.Get("title_passkey"), Intro: t.Get("passkey_register_intro"), Next: next,
		Passkey: s.passkeyButton(t, ceremonyRegister)})
}

func (s *Server) registerSession(w http.ResponseWriter, r *http.Request, t texts) (identity.Session, bool) {
	if !s.Passkeys() {
		http.NotFound(w, r)
		return identity.Session{}, false
	}
	if !s.formOK(r) {
		s.reply(w, http.StatusForbidden, replyError{t.Get("expired_form")})
		return identity.Session{}, false
	}
	sess, err := s.recentSession(r)
	switch {
	case errors.Is(err, identity.ErrNoSession):
		s.reply(w, http.StatusUnauthorized, replyError{t.Get("not_signed_in")})
		return identity.Session{}, false
	case errors.Is(err, ErrNotRecent):
		s.reply(w, http.StatusUnauthorized, replyError{t.Get("passkey_confirm_first")})
		return identity.Session{}, false
	case err != nil:
		s.passkeyUnavailable(w, r, t, err)
		return identity.Session{}, false
	}
	return sess, true
}

func (s *Server) registerBegin(w http.ResponseWriter, r *http.Request) {
	t := s.texts(r)
	sess, ok := s.registerSession(w, r, t)
	if !ok {
		return
	}
	options, err := s.BeginPasskey(r.Context(), sess.Principal.ID, sess.Handle())
	if err != nil {
		s.passkeyUnavailable(w, r, t, err)
		return
	}
	s.reply(w, http.StatusOK, options)
}

func (s *Server) registerFinish(w http.ResponseWriter, r *http.Request) {
	t := s.texts(r)
	sess, ok := s.registerSession(w, r, t)
	if !ok {
		return
	}
	_, err := s.FinishPasskey(r.Context(), sess.Principal.ID, sess.Handle(), []byte(r.PostFormValue("response")), r.PostFormValue("label"))
	switch {
	case errors.Is(err, ErrNoCeremony):
		s.reply(w, http.StatusBadRequest, replyError{t.Get("pending_gone")})
	case errors.Is(err, identity.ErrPasskeyRefused), errors.Is(err, identity.ErrPasskeyTaken):
		s.reply(w, http.StatusBadRequest, replyError{t.Get("passkey_failed")})
	case err != nil:
		s.passkeyUnavailable(w, r, t, err)
	default:
		s.reply(w, http.StatusOK, replyNext{LocalPath(r.PostFormValue("next"))})
	}
}

// BeginPasskey starts registering a passkey for userID from the session whose handle is handle,
// and returns the options for navigator.credentials.create. The caller checks the sign-in is
// recent; the ceremony is bound to that session, answered once, within 5 minutes.
func (s *Server) BeginPasskey(ctx context.Context, userID, handle string) (json.RawMessage, error) {
	rp, st, ok := s.passkeyParts()
	if !ok {
		return nil, ErrPasskeysOff
	}
	u, err := s.directory().Get(ctx, userID)
	if err != nil {
		return nil, err
	}
	if u.Kind == identity.Service {
		return nil, ErrServiceAccount
	}
	have, err := st.List(ctx, userID)
	if err != nil {
		return nil, err
	}
	options, state, err := rp.BeginRegistration(u, have)
	if err != nil {
		return nil, err
	}
	if err := s.keep(ctx, registerKey(userID, handle), ceremony{kind: ceremonyRegister, userID: userID, state: state}); err != nil {
		return nil, err
	}
	return options, nil
}

// FinishPasskey stores the passkey response proves under label, gives the user a new stamp and
// ends their other sessions. It is ErrNoCeremony without a BeginPasskey of this session, and
// identity.ErrPasskeyRefused when the response does not verify.
func (s *Server) FinishPasskey(ctx context.Context, userID, handle string, response []byte, label string) (identity.Passkey, error) {
	rp, st, ok := s.passkeyParts()
	if !ok {
		return identity.Passkey{}, ErrPasskeysOff
	}
	c, ok := s.take(ctx, registerKey(userID, handle), ceremonyRegister)
	if !ok || c.userID != userID {
		return identity.Passkey{}, ErrNoCeremony
	}
	u, err := s.directory().Get(ctx, userID)
	if err != nil {
		return identity.Passkey{}, err
	}
	p, err := rp.FinishRegistration(u, c.state, response)
	if err != nil {
		return identity.Passkey{}, err
	}
	p.Label, p.Created = PasskeyLabel(label), s.now()
	if err := st.Put(ctx, p); err != nil {
		return identity.Passkey{}, err
	}
	if _, err := s.Accounts().PasskeysChanged(ctx, u, handle, PasskeyCreated, p); err != nil {
		return identity.Passkey{}, err
	}
	return p, nil
}

// PasskeyLabel is label trimmed to at most 64 characters, "passkey" when empty.
func PasskeyLabel(label string) string {
	label = strings.TrimSpace(label)
	if label == "" {
		return "passkey"
	}
	if r := []rune(label); len(r) > passkeyLabelMax {
		label = string(r[:passkeyLabelMax])
	}
	return label
}

func (s *Server) confirmSession(w http.ResponseWriter, r *http.Request, t texts) (identity.Session, bool) {
	if !s.Passkeys() {
		http.NotFound(w, r)
		return identity.Session{}, false
	}
	if !s.formOK(r) {
		s.reply(w, http.StatusForbidden, replyError{t.Get("expired_form")})
		return identity.Session{}, false
	}
	sess, err := s.opts.Sessions.Get(r.Context(), s.opts.Cookies.Of(r))
	switch {
	case errors.Is(err, identity.ErrNoSession), err == nil && sess.Principal.Kind != kernel.User:
		s.reply(w, http.StatusUnauthorized, replyError{t.Get("not_signed_in")})
		return identity.Session{}, false
	case err != nil:
		s.passkeyUnavailable(w, r, t, err)
		return identity.Session{}, false
	}
	return sess, !s.passkeyThrottled(w, r, t)
}

func (s *Server) confirmPasskeyBegin(w http.ResponseWriter, r *http.Request) {
	t := s.texts(r)
	sess, ok := s.confirmSession(w, r, t)
	if !ok {
		return
	}
	ctx := r.Context()
	rp, st, _ := s.passkeyParts()
	have, err := st.List(ctx, sess.Principal.ID)
	if err != nil {
		s.passkeyUnavailable(w, r, t, err)
		return
	}
	if len(have) == 0 {
		s.reply(w, http.StatusBadRequest, replyError{t.Get("passkey_failed")})
		return
	}
	options, state, err := rp.BeginVerify(sess.Principal.ID, have)
	if err != nil {
		s.passkeyUnavailable(w, r, t, err)
		return
	}
	c := ceremony{kind: ceremonyConfirm, userID: sess.Principal.ID, state: state, ip: s.opts.ClientIP.Of(r)}
	if err := s.keep(ctx, confirmKey(sess.Principal.ID, sess.Handle()), c); err != nil {
		s.passkeyUnavailable(w, r, t, err)
		return
	}
	s.reply(w, http.StatusOK, json.RawMessage(options))
}

func (s *Server) confirmPasskeyFinish(w http.ResponseWriter, r *http.Request) {
	t := s.texts(r)
	sess, ok := s.confirmSession(w, r, t)
	if !ok {
		return
	}
	ctx := r.Context()
	rp, st, _ := s.passkeyParts()
	c, ok := s.take(ctx, confirmKey(sess.Principal.ID, sess.Handle()), ceremonyConfirm)
	if !ok || c.userID != sess.Principal.ID {
		s.reply(w, http.StatusBadRequest, replyError{t.Get("pending_gone")})
		return
	}
	got, err := rp.FinishLogin(ctx, c.state, []byte(r.PostFormValue("response")), s.passkeyOwner)
	if err == nil && got.Cloned {
		err = identity.ErrSignCountStale
	}
	if err == nil {
		err = st.UpdateSignCount(ctx, got.Passkey.CredentialID, got.Passkey.SignCount, got.Passkey.BackupState, s.now())
	}
	if err == nil && (!got.UserVerified || got.User.Disabled || got.User.ID != c.userID) {
		err = identity.ErrPasskeyRefused
	}
	if s.passkeyRefused(w, r, t, err, c, got) {
		return
	}
	key := amrHardwareKey
	if got.Passkey.BackupEligible {
		key = amrSoftwareKey
	}
	amr := slices.Clone(sess.Info.Amr)
	for _, m := range []string{key, amrUserPresence} {
		if !slices.Contains(amr, m) {
			amr = append(amr, m)
		}
	}
	sess.Info.Amr, sess.Info.Acr, sess.Info.AuthTime = amr, s.acr(), s.now()
	if err := s.rotateSession(w, r, sess); err != nil {
		s.passkeyUnavailable(w, r, t, err)
		return
	}
	s.reply(w, http.StatusOK, replyNext{LocalPath(r.PostFormValue("next"))})
}
