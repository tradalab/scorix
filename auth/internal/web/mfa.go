package web

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"html/template"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"rsc.io/qr"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/totp"
	"github.com/tradalab/scorix/webreq"
)

const (
	totpDigits  = 6
	factorLabel = "authenticator"
)

type enrolling struct {
	userID      string
	secret      []byte
	uri         string
	next        string
	keep        string
	pending     [32]byte
	fromPending bool
	first       pendingLocal
	expires     time.Time
}

func (s *Server) issuer(r *http.Request) string {
	if s.opts.MFAIssuer != "" {
		return s.opts.MFAIssuer
	}
	host := webreq.Of(r).Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if host == "" {
		return "scorix"
	}
	return host
}

func qrImage(uri string) template.URL {
	code, err := qr.Encode(uri, qr.M)
	if err != nil {
		return ""
	}
	code.Scale = 4
	return template.URL("data:image/png;base64," + base64.StdEncoding.EncodeToString(code.PNG()))
}

func (s *Server) codeField(t texts) []field {
	return []field{{Name: "code", Type: "text", Label: t.Get("mfa_code"), Auto: "one-time-code", Required: true, Focus: true}}
}

func (s *Server) renderMFA(w http.ResponseWriter, r *http.Request, status int, msg string) {
	t := s.texts(r)
	v := view{T: t, Title: t.Get("title_mfa"), Intro: t.Get("mfa_intro"), Error: msg,
		Action: s.Path("/mfa"), Submit: t.Get("confirm"), Fields: s.codeField(t)}
	if _, p, ok := s.pending(r); ok {
		if has, err := s.hasPasskeys(r.Context(), p.userID); err == nil && has {
			v.Passkey = s.passkeyButton(t, ceremonySecond)
		}
	}
	s.render(w, r, status, v)
}

func (s *Server) mfaPage(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := s.pendingAt(r, stepMFA); !ok {
		s.renderLogin(w, r, http.StatusOK, s.texts(r).Get("pending_gone"), "")
		return
	}
	s.renderMFA(w, r, http.StatusOK, "")
}

func isRecoveryCode(code string) bool {
	n := 0
	for _, c := range code {
		if c != ' ' && c != '-' {
			n++
		}
	}
	return n > totpDigits
}

func checkCode(ctx context.Context, mfa *identity.MFA, userID, code string) error {
	code = strings.TrimSpace(code)
	if isRecoveryCode(code) {
		return mfa.UseRecoveryCode(ctx, userID, code)
	}
	return mfa.CheckTOTP(ctx, userID, code)
}

func (s *Server) mfaSubmit(w http.ResponseWriter, r *http.Request) {
	t := s.texts(r)
	key, p, ok := s.pendingAt(r, stepMFA)
	if !ok {
		s.renderLogin(w, r, http.StatusBadRequest, t.Get("pending_gone"), "")
		return
	}
	if !s.formOK(r) {
		s.renderMFA(w, r, http.StatusForbidden, t.Get("expired_form"))
		return
	}
	mfa, dir := s.MFA(), s.directory()
	if mfa == nil || dir == nil {
		s.unavailable(w, r, t, errors.New("web: no second factor store is attached"))
		return
	}
	ctx := r.Context()
	err := checkCode(ctx, mfa, p.userID, r.PostFormValue("code"))
	if s.mfaRefused(w, r, err, p.userID, func(status int, msg string) { s.renderMFA(w, r, status, msg) }) {
		return
	}
	u, err := dir.Get(ctx, p.userID)
	if err != nil {
		s.unavailable(w, r, t, err)
		return
	}
	if u.Disabled {
		s.render(w, r, http.StatusForbidden, view{T: t, Title: t.Get("title_login"), Error: t.Get("disabled")})
		return
	}
	s.endPending(w, r, key)
	s.signIn(w, r, u, p.amr("otp"), p.to)
}

func (s *Server) mfaRefused(w http.ResponseWriter, r *http.Request, err error, userID string, again func(status int, msg string)) bool {
	t := s.texts(r)
	var th *identity.ThrottledError
	switch {
	case err == nil:
		return false
	case errors.As(err, &th):
		s.throttled(w, th.Wait)
		s.emit(r, identity.EventSignInThrottled, userID, map[string]any{"factor": identity.FactorTOTP, "wait_s": int(th.Wait.Seconds())})
		again(http.StatusTooManyRequests, t.Get("throttled", "wait", t.wait(th.Wait)))
	case errors.Is(err, identity.ErrMFAFailed):
		s.emit(r, identity.EventSignInFailed, userID, map[string]any{"factor": identity.FactorTOTP})
		again(http.StatusUnauthorized, t.Get("wrong_code"))
	case errors.Is(err, identity.ErrNoSeal):
		logf(r.Context(), "web: second factor enrolment refused", "err", err)
		s.render(w, r, http.StatusServiceUnavailable, view{T: t, Title: t.Get("title_enroll"), Error: t.Get("no_seal")})
	default:
		s.unavailable(w, r, t, err)
	}
	return true
}

func (s *Server) enrollFor(r *http.Request) (enrolling, bool, error) {
	if key, p, ok := s.pendingAt(r, stepEnroll); ok {
		return enrolling{userID: p.userID, next: p.to.next, pending: key, fromPending: true, first: p}, true, nil
	}
	sess, err := s.recentSession(r)
	if errors.Is(err, identity.ErrNoSession) {
		return enrolling{}, false, nil
	}
	if err != nil {
		return enrolling{}, false, err
	}
	return enrolling{userID: sess.Principal.ID, next: LocalPath(r.URL.Query().Get("next")), keep: sess.Handle()}, true, nil
}

func (s *Server) enrolGone(r *http.Request, e enrolling) (string, error) {
	if e.fromPending {
		key, p, ok := s.pendingAt(r, stepEnroll)
		if !ok || key != e.pending || p.userID != e.userID {
			return "pending_gone", nil
		}
		return "", nil
	}
	sess, err := s.opts.Sessions.Get(r.Context(), s.opts.Cookies.Of(r))
	switch {
	case errors.Is(err, identity.ErrNoSession):
		return "not_signed_in", nil
	case err != nil:
		return "", err
	case sess.Principal.ID != e.userID || sess.Handle() != e.keep:
		return "not_signed_in", nil
	}
	return "", nil
}

func (s *Server) enrollPage(w http.ResponseWriter, r *http.Request) {
	t := s.texts(r)
	e, ok, err := s.enrollFor(r)
	switch {
	case errors.Is(err, ErrNotRecent):
		back := s.Path("/mfa/enroll?") + url.Values{"next": {LocalPath(r.URL.Query().Get("next"))}}.Encode()
		http.Redirect(w, r, s.Path("/confirm?")+url.Values{"next": {back}}.Encode(), http.StatusFound)
		return
	case err != nil:
		s.unavailable(w, r, t, err)
		return
	case !ok:
		s.renderLogin(w, r, http.StatusOK, t.Get("not_signed_in"), "")
		return
	}
	dir := s.directory()
	if s.MFA() == nil || dir == nil {
		s.unavailable(w, r, t, errors.New("web: no second factor store is attached"))
		return
	}
	u, err := dir.Get(r.Context(), e.userID)
	if err != nil {
		s.unavailable(w, r, t, err)
		return
	}
	if e.secret, e.uri, err = identity.EnrollTOTP(s.issuer(r), u); err != nil {
		s.unavailable(w, r, t, err)
		return
	}
	token, err := newToken()
	if err != nil {
		s.unavailable(w, r, t, err)
		return
	}
	e.expires = s.now().Add(s.opts.Lifetimes.Or().TOTPEnrol)
	if err := s.keepPending(r.Context(), kindEnroll, pendingKey(sha256.Sum256([]byte(token))), "", false, e.expires, e); err != nil {
		s.unavailable(w, r, t, err)
		return
	}
	s.renderEnroll(w, r, http.StatusOK, "", e, token)
}

func (s *Server) renderEnroll(w http.ResponseWriter, r *http.Request, status int, msg string, e enrolling, token string) {
	t := s.texts(r)
	s.render(w, r, status, view{T: t, Title: t.Get("title_enroll"), Intro: t.Get("enroll_intro"), Error: msg,
		QR: qrImage(e.uri), Lines: []string{e.uri, t.Get("enroll_secret", "secret", totp.Encode(e.secret))},
		Action: s.Path("/mfa/enroll"), Submit: t.Get("confirm"), Fields: s.codeField(t), Hidden: []field{{Name: "enroll", Value: token}}})
}

func (s *Server) enrollSubmit(w http.ResponseWriter, r *http.Request) {
	t := s.texts(r)
	token := r.PostFormValue("enroll")
	sum := sha256.Sum256([]byte(token))
	e, _, ok := loadPending[enrolling](r.Context(), s, kindEnroll, pendingKey(sum), false)
	if !ok || s.now().After(e.expires) {
		s.renderLogin(w, r, http.StatusBadRequest, t.Get("pending_gone"), "")
		return
	}
	if !s.formOK(r) {
		s.renderEnroll(w, r, http.StatusForbidden, t.Get("expired_form"), e, token)
		return
	}
	if gone, err := s.enrolGone(r, e); err != nil {
		s.unavailable(w, r, t, err)
		return
	} else if gone != "" {
		s.renderLogin(w, r, http.StatusUnauthorized, t.Get(gone), "")
		return
	}
	mfa, dir := s.MFA(), s.directory()
	if mfa == nil || dir == nil {
		s.unavailable(w, r, t, errors.New("web: no second factor store is attached"))
		return
	}
	ctx := r.Context()
	err := mfa.ConfirmTOTP(ctx, e.userID, e.secret, strings.TrimSpace(r.PostFormValue("code")), factorLabel)
	if s.mfaRefused(w, r, err, e.userID, func(status int, msg string) { s.renderEnroll(w, r, status, msg, e, token) }) {
		return
	}
	s.dropPending(ctx, kindEnroll, pendingKey(sum))
	codes, hashes, err := identity.NewRecoveryCodes()
	if err == nil {
		err = mfa.Store.SetRecoveryCodes(ctx, e.userID, hashes)
	}
	var u identity.User
	if err == nil {
		u, err = dir.Get(ctx, e.userID)
	}
	if err == nil {
		u, err = s.Accounts().FactorsChanged(ctx, u, e.keep)
	}
	if err != nil {
		s.unavailable(w, r, t, err)
		return
	}
	if e.fromPending {
		s.endPending(w, r, e.pending)
		if err := s.startSignIn(w, r, u, e.first.amr("otp"), e.first.to.link); err != nil {
			s.signInFailed(w, r, err)
			return
		}
	}
	s.render(w, r, http.StatusOK, view{T: t, Title: t.Get("title_recovery"), Intro: t.Get("recovery_intro"), Lines: codes,
		Continue: &button{Label: t.Get("continue"), URL: LocalPath(e.next)}})
}
