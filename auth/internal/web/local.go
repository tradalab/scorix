package web

import (
	"context"
	"crypto/sha256"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/password"
	"github.com/tradalab/scorix/observe"
)

const setupLifetime = 30 * time.Minute

type pendingLocal struct {
	userID  string
	to      arrival
	step    string
	first   []string
	stamp   string
	expires time.Time
}

const (
	stepPassword = "password"
	stepMFA      = "mfa"
	stepPasskey  = "passkey"
	stepEnroll   = "enroll"
)

var stepPath = map[string]string{stepPassword: "/password", stepMFA: "/mfa", stepPasskey: "/mfa/passkey", stepEnroll: "/mfa/enroll"}

var passwordAmr = []string{"pwd"}

func (p pendingLocal) amr(factor ...string) []string {
	first := p.first
	if len(first) == 0 {
		first = passwordAmr
	}
	return append(slices.Clone(first), factor...)
}

func logf(ctx context.Context, msg string, args ...any) {
	observe.Log(ctx).Warn(msg, args...)
}

func (s *Server) throttler() (*identity.Throttler, bool) {
	_, creds := s.stores()
	if creds == nil {
		return nil, false
	}
	return &identity.Throttler{Creds: creds, Now: s.opts.Now}, true
}

func (s *Server) wait(ctx context.Context, th *identity.Throttler, keys ...string) (time.Duration, error) {
	var longest time.Duration
	for _, k := range keys {
		d, err := th.Allow(ctx, k)
		if err != nil {
			return 0, err
		}
		longest = max(longest, d)
	}
	return longest, nil
}

func (s *Server) throttled(w http.ResponseWriter, wait time.Duration) {
	w.Header().Set("Retry-After", strconv.Itoa(int((wait+time.Second-1)/time.Second)))
}

func (s *Server) loginSubmit(w http.ResponseWriter, r *http.Request) {
	t := s.texts(r)
	next := r.PostFormValue("next")
	if !s.formOK(r) {
		s.renderLogin(w, r, http.StatusForbidden, t.Get("expired_form"), next)
		return
	}
	u, ok := s.provePassword(w, r, r.PostFormValue("username"), nil, func(status int, msg string) { s.renderLogin(w, r, status, msg, next) })
	if !ok {
		return
	}
	s.afterPassword(w, r, u, arrival{next: next})
}

func (s *Server) provePassword(w http.ResponseWriter, r *http.Request, login string, event map[string]any, again func(status int, msg string)) (identity.User, bool) {
	t := s.texts(r)
	users, creds := s.stores()
	th, ok := s.throttler()
	if !ok {
		s.unavailable(w, r, t, nil)
		return identity.User{}, false
	}
	ctx := r.Context()
	ip := s.opts.ClientIP.Of(r)
	data := map[string]any{"login": login}
	maps.Copy(data, event)
	release, err := th.Hold(ctx, identity.AccountKey(login))
	if err != nil {
		s.unavailable(w, r, t, err)
		return identity.User{}, false
	}
	defer release()
	wait, err := s.wait(ctx, th, identity.AccountKey(login), s.ipKey(r))
	if err != nil {
		s.unavailable(w, r, t, err)
		return identity.User{}, false
	}
	if wait > 0 {
		s.throttled(w, wait)
		observe.Log(ctx).Info("web: sign-in throttled", "ip", ip, "wait", wait)
		data["wait_s"] = int(wait.Seconds())
		s.emit(r, identity.EventSignInThrottled, s.userIDOf(ctx, users, login), data)
		again(http.StatusTooManyRequests, t.Get("throttled", "wait", t.wait(wait)))
		return identity.User{}, false
	}
	u, err := identity.Authenticate(ctx, users, creds, login, r.PostFormValue("password"))
	if err == nil && (u.Expired(s.now()) || s.opts.LocalAllowed != nil && !s.opts.LocalAllowed(u)) {
		err = identity.ErrSignInFailed
	}
	switch {
	case errors.Is(err, identity.ErrSignInFailed):
		for _, k := range []string{identity.AccountKey(login), s.ipKey(r)} {
			if ferr := th.Fail(ctx, k); ferr != nil {
				s.unavailable(w, r, t, ferr)
				return identity.User{}, false
			}
		}
		observe.Log(ctx).Info("web: sign-in failed", "ip", ip)
		s.emit(r, identity.EventSignInFailed, s.userIDOf(ctx, users, login), data)
		again(http.StatusUnauthorized, t.Get("wrong"))
		return identity.User{}, false
	case err != nil:
		s.unavailable(w, r, t, err)
		return identity.User{}, false
	}
	if err := th.Succeed(ctx, identity.AccountKey(login)); err != nil {
		s.unavailable(w, r, t, err)
		return identity.User{}, false
	}
	return u, true
}

func (s *Server) afterPassword(w http.ResponseWriter, r *http.Request, u identity.User, to arrival) {
	if u.MustChange && s.opts.Htpasswd == nil {
		if s.Accounts().TempPasswordExpired(u) {
			s.emit(r, identity.EventSignInFailed, u.ID, map[string]any{"factor": "pwd", "reason": "temporary_password_expired"})
			s.renderLogin(w, r, http.StatusUnauthorized, s.texts(r).Get("temp_expired"), to.next)
			return
		}
		s.beginPending(w, r, u, to, stepPassword, passwordAmr)
		return
	}
	s.afterFirstFactor(w, r, u, to, passwordAmr)
}

func (s *Server) userIDOf(ctx context.Context, users identity.UserStore, login string) string {
	if users == nil || login == "" {
		return ""
	}
	u, err := users.ByLogin(ctx, login)
	if err != nil {
		return ""
	}
	return u.ID
}

func (s *Server) afterFirstFactor(w http.ResponseWriter, r *http.Request, u identity.User, to arrival, first []string) {
	if u.Disabled || u.Expired(s.now()) {
		s.emit(r, identity.EventSignInFailed, u.ID, map[string]any{"factor": strings.Join(first, "+")})
		s.renderLogin(w, r, http.StatusUnauthorized, s.texts(r).Get("wrong"), to.next)
		return
	}
	step, err := s.needsSecondFactor(r.Context(), u)
	if err != nil {
		s.unavailable(w, r, s.texts(r), err)
		return
	}
	if step != "" {
		s.beginPending(w, r, u, to, step, first)
		return
	}
	s.signIn(w, r, u, first, to)
}

func (s *Server) needsSecondFactor(ctx context.Context, u identity.User) (string, error) {
	if s.opts.Htpasswd != nil && u.Source == "htpasswd" {
		return "", nil
	}
	st, _ := s.attached()
	if st.MFA == nil {
		return "", nil
	}
	_, err := st.MFA.Factor(ctx, u.ID, identity.FactorTOTP)
	switch {
	case err == nil:
		return stepMFA, nil
	case !errors.Is(err, identity.ErrNoFactor):
		return "", err
	}
	if has, err := s.hasPasskeys(ctx, u.ID); err != nil || has {
		return stepPasskey, err
	}
	acc := s.Accounts()
	for _, role := range s.opts.MFARequired {
		held, err := acc.Holds(ctx, u, role)
		if err != nil {
			return "", err
		}
		if held {
			return stepEnroll, nil
		}
	}
	return "", nil
}

func (s *Server) beginPending(w http.ResponseWriter, r *http.Request, u identity.User, to arrival, step string, first []string) {
	token, err := newToken()
	if err != nil {
		s.unavailable(w, r, s.texts(r), err)
		return
	}
	to.next = LocalPath(to.next)
	p := pendingLocal{userID: u.ID, to: to, step: step, first: first, stamp: u.Stamp, expires: s.now().Add(pendingTimeout)}
	if err := s.keepPending(r.Context(), kindLocal, pendingKey(sha256.Sum256([]byte(token))), "", false, p.expires, p); err != nil {
		s.unavailable(w, r, s.texts(r), err)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: s.cookie(r, pendingCookie), Value: token, Path: s.cookiePath(), HttpOnly: true, Secure: secure(r), SameSite: http.SameSiteStrictMode, MaxAge: int(pendingTimeout.Seconds())})
	http.Redirect(w, r, s.Path(stepPath[step]), http.StatusSeeOther)
}

func (s *Server) endPending(w http.ResponseWriter, r *http.Request, key [32]byte) {
	s.dropPending(r.Context(), kindLocal, pendingKey(key))
	http.SetCookie(w, &http.Cookie{Name: s.cookie(r, pendingCookie), Path: s.cookiePath(), MaxAge: -1, HttpOnly: true, Secure: secure(r)})
}

func (s *Server) pendingAt(r *http.Request, step string) ([32]byte, pendingLocal, bool) {
	key, p, ok := s.pending(r)
	return key, p, ok && p.step == step
}

func (s *Server) pending(r *http.Request) ([32]byte, pendingLocal, bool) {
	c, err := r.Cookie(s.cookie(r, pendingCookie))
	if err != nil || c.Value == "" {
		return [32]byte{}, pendingLocal{}, false
	}
	key := sha256.Sum256([]byte(c.Value))
	p, _, ok := loadPending[pendingLocal](r.Context(), s, kindLocal, pendingKey(key), false)
	if !ok || s.now().After(p.expires) || !s.pendingUserLive(r.Context(), p) {
		return key, pendingLocal{}, false
	}
	return key, p, true
}

func (s *Server) pendingUserLive(ctx context.Context, p pendingLocal) bool {
	users, _ := s.stores()
	if users == nil {
		return false
	}
	u, err := users.Get(ctx, p.userID)
	if err != nil {
		if !errors.Is(err, identity.ErrNoUser) {
			logf(ctx, "web: the user of a pending sign-in could not be read", "err", err)
		}
		return false
	}
	return u.Stamp == p.stamp && !u.Disabled && !u.Expired(s.now())
}

func (s *Server) renderPassword(w http.ResponseWriter, r *http.Request, status int, msg string) {
	t := s.texts(r)
	_, p, _ := s.pendingAt(r, stepPassword)
	minLen := s.minLen(r.Context(), p.userID)
	s.render(w, r, status, view{T: t, Title: t.Get("title_password"), Intro: t.Get("password_intro"), Error: msg,
		Action: s.Path("/password"), Submit: t.Get("save"), Fields: newPasswordFields(t, minLen), Hint: passwordHint(t, minLen)})
}

func (s *Server) passwordPage(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := s.pendingAt(r, stepPassword); !ok {
		t := s.texts(r)
		s.renderLogin(w, r, http.StatusOK, t.Get("pending_gone"), "")
		return
	}
	s.renderPassword(w, r, http.StatusOK, "")
}

func (s *Server) passwordSubmit(w http.ResponseWriter, r *http.Request) {
	t := s.texts(r)
	key, p, ok := s.pendingAt(r, stepPassword)
	if !ok {
		s.renderLogin(w, r, http.StatusBadRequest, t.Get("pending_gone"), "")
		return
	}
	if !s.formOK(r) {
		s.renderPassword(w, r, http.StatusForbidden, t.Get("expired_form"))
		return
	}
	pw := r.PostFormValue("password")
	if pw != r.PostFormValue("repeat") {
		s.renderPassword(w, r, http.StatusBadRequest, t.Get("mismatch"))
		return
	}
	acc := s.Accounts()
	dir, err := acc.dir()
	if err != nil {
		s.unavailable(w, r, t, err)
		return
	}
	u, err := dir.Get(r.Context(), p.userID)
	if err == nil {
		var same bool
		if same, err = s.isCurrentPassword(r.Context(), u.ID, pw); err == nil && same {
			s.renderPassword(w, r, http.StatusBadRequest, t.Get("same_password"))
			return
		}
	}
	if err == nil {
		u, err = acc.SetPassword(r.Context(), u, pw, false, "")
	}
	if msg := s.passwordError(t, err, s.minLen(r.Context(), p.userID)); msg != "" {
		s.renderPassword(w, r, http.StatusBadRequest, msg)
		return
	}
	if err != nil {
		s.unavailable(w, r, t, err)
		return
	}
	s.endPending(w, r, key)
	s.afterPassword(w, r, u, p.to)
}

func (s *Server) isCurrentPassword(ctx context.Context, userID, pw string) (bool, error) {
	_, creds := s.stores()
	if creds == nil {
		return false, nil
	}
	phc, err := creds.Password(ctx, userID)
	if errors.Is(err, identity.ErrNoPassword) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	ok, _, err := password.Verify(phc, pw)
	return ok, err
}

type confirmWays struct{ password, code, passkey bool }

func (c confirmWays) any() bool { return c.password || c.passkey }

func (s *Server) renderConfirm(w http.ResponseWriter, r *http.Request, status int, msg, next string) {
	t := s.texts(r)
	_, _, ways, err := s.confirmable(r)
	if err != nil || !ways.any() {
		ways = confirmWays{password: true}
	}
	v := view{T: t, Title: t.Get("title_confirm"), Intro: t.Get("confirm_intro"), Error: msg, Next: next}
	if ways.password {
		v.Action, v.Submit = s.Path("/confirm"), t.Get("confirm")
		v.Fields = []field{{Name: "password", Type: "password", Label: t.Get("password"), Auto: "current-password", Required: true, Focus: true}}
		if ways.code {
			v.Intro = t.Get("confirm_code_intro")
			v.Fields = append(v.Fields, field{Name: "code", Type: "text", Label: t.Get("mfa_code"), Auto: "one-time-code", Required: true})
		}
	} else {
		v.Intro = t.Get("confirm_passkey_intro")
	}
	if ways.passkey {
		v.Passkey = s.passkeyButton(t, ceremonyConfirm)
	}
	s.render(w, r, status, v)
}

func (s *Server) confirmable(r *http.Request) (identity.Session, identity.User, confirmWays, error) {
	sess, err := s.opts.Sessions.Get(r.Context(), s.opts.Cookies.Of(r))
	if err != nil {
		return identity.Session{}, identity.User{}, confirmWays{}, err
	}
	u, ways, err := s.waysOf(r.Context(), sess.Principal.ID)
	return sess, u, ways, err
}

func (s *Server) waysOf(ctx context.Context, userID string) (identity.User, confirmWays, error) {
	users, creds := s.stores()
	if users == nil {
		return identity.User{}, confirmWays{}, nil
	}
	u, err := users.Get(ctx, userID)
	if errors.Is(err, identity.ErrNoUser) {
		return identity.User{}, confirmWays{}, nil
	}
	if err != nil {
		return identity.User{}, confirmWays{}, err
	}
	var ways confirmWays
	if _, err := creds.Password(ctx, u.ID); err == nil {
		ways.password = true
	} else if !errors.Is(err, identity.ErrNoPassword) {
		return u, ways, err
	}
	if ways.passkey, err = s.hasPasskeys(ctx, u.ID); err != nil {
		return u, ways, err
	}
	if st, _ := s.attached(); st.MFA != nil {
		_, err := st.MFA.Factor(ctx, u.ID, identity.FactorTOTP)
		if err != nil && !errors.Is(err, identity.ErrNoFactor) {
			return u, ways, err
		}
		ways.code = err == nil
	}
	ways.password = ways.password && (ways.code || !ways.passkey)
	return u, ways, nil
}

// Confirmable reports whether userID can confirm it is them on the confirm page, which renews
// the sign-in time, and whether that also meets acr: a passkey, or a password with a code, does.
func (s *Server) Confirmable(ctx context.Context, userID, acr string) (bool, error) {
	_, ways, err := s.waysOf(ctx, userID)
	if err != nil || acr == "" {
		return ways.any(), err
	}
	return (ways.passkey || ways.password && ways.code) && acr == s.acr(), nil
}

func (s *Server) confirmPage(w http.ResponseWriter, r *http.Request) {
	next := r.URL.Query().Get("next")
	_, _, ways, err := s.confirmable(r)
	switch {
	case errors.Is(err, identity.ErrNoSession):
		s.renderLogin(w, r, http.StatusOK, s.texts(r).Get("not_signed_in"), next)
	case err != nil:
		s.unavailable(w, r, s.texts(r), err)
	case !ways.any() && len(s.providers) > 0:
		http.Redirect(w, r, s.Path("/login?max_age=0&next=")+url.QueryEscape(LocalPath(next)), http.StatusFound)
	case !ways.any():
		s.renderLogin(w, r, http.StatusOK, s.texts(r).Get("not_signed_in"), next)
	default:
		s.renderConfirm(w, r, http.StatusOK, "", next)
	}
}

func (s *Server) confirmSubmit(w http.ResponseWriter, r *http.Request) {
	t := s.texts(r)
	next := r.PostFormValue("next")
	if !s.formOK(r) {
		s.renderConfirm(w, r, http.StatusForbidden, t.Get("expired_form"), next)
		return
	}
	sess, u, ways, err := s.confirmable(r)
	switch {
	case errors.Is(err, identity.ErrNoSession), err == nil && !ways.password:
		s.renderLogin(w, r, http.StatusUnauthorized, t.Get("not_signed_in"), next)
		return
	case err != nil:
		s.unavailable(w, r, t, err)
		return
	}
	ctx := r.Context()
	users, creds := s.stores()
	th, _ := s.throttler()
	release, err := th.Hold(ctx, identity.AccountKey(u.Login))
	if err != nil {
		s.unavailable(w, r, t, err)
		return
	}
	defer release()
	wait, err := s.wait(ctx, th, identity.AccountKey(u.Login), s.ipKey(r))
	if err != nil {
		s.unavailable(w, r, t, err)
		return
	}
	if wait > 0 {
		s.throttled(w, wait)
		s.renderConfirm(w, r, http.StatusTooManyRequests, t.Get("throttled", "wait", t.wait(wait)), next)
		return
	}
	got, err := identity.Authenticate(ctx, users, creds, u.Login, r.PostFormValue("password"))
	if err == nil && got.ID != u.ID {
		err = identity.ErrSignInFailed
	}
	switch {
	case errors.Is(err, identity.ErrSignInFailed):
		for _, k := range []string{identity.AccountKey(u.Login), s.ipKey(r)} {
			if ferr := th.Fail(ctx, k); ferr != nil {
				s.unavailable(w, r, t, ferr)
				return
			}
		}
		s.renderConfirm(w, r, http.StatusUnauthorized, t.Get("wrong"), next)
		return
	case err != nil:
		s.unavailable(w, r, t, err)
		return
	}
	if err := th.Succeed(ctx, identity.AccountKey(u.Login)); err != nil {
		s.unavailable(w, r, t, err)
		return
	}
	proved := []string{"pwd"}
	if ways.code {
		mfa := s.MFA()
		if mfa == nil {
			s.unavailable(w, r, t, errors.New("web: no second factor store is attached"))
			return
		}
		err := checkCode(ctx, mfa, u.ID, r.PostFormValue("code"))
		if s.mfaRefused(w, r, err, u.ID, func(status int, msg string) { s.renderConfirm(w, r, status, msg, next) }) {
			return
		}
		proved, sess.Info.Acr = append(proved, "otp"), s.acr()
	}
	sess.Info.AuthTime = s.now()
	for _, m := range proved {
		if !slices.Contains(sess.Info.Amr, m) {
			sess.Info.Amr = append(sess.Info.Amr, m)
		}
	}
	if err := s.rotateSession(w, r, sess); err != nil {
		s.unavailable(w, r, t, err)
		return
	}
	http.Redirect(w, r, LocalPath(next), http.StatusSeeOther)
}

// FirstAdmin readies the first administrator while the directory holds no user. With login and
// passwordFile set it creates that admin and returns ""; else it returns the one-time path
// "<prefix>/setup#<token>", valid 30 minutes. With a user present it does nothing.
func (s *Server) FirstAdmin(ctx context.Context, login, passwordFile string) (string, error) {
	acc := s.Accounts()
	dir, err := acc.dir()
	if err != nil {
		return "", err
	}
	if (login == "") != (passwordFile == "") {
		return "", errors.New("web: set both SCORIX_WEB_ADMIN_LOGIN and SCORIX_WEB_ADMIN_PASSWORD_FILE, or neither")
	}
	n, err := dir.Count(ctx)
	if err != nil || n > 0 {
		return "", err
	}
	if login != "" {
		raw, err := os.ReadFile(passwordFile)
		if err != nil {
			return "", err
		}
		pw := strings.TrimRight(string(raw), "\r\n")
		if _, err := acc.Create(ctx, identity.User{Login: login}, pw, []string{s.adminRole()}); err != nil && !errors.Is(err, identity.ErrLoginTaken) {
			return "", err
		}
		return "", nil
	}
	token, err := newToken()
	if err != nil {
		return "", err
	}
	if err := s.keepPending(ctx, kindSetup, pendingKey(sha256.Sum256([]byte(token))), "", false, s.now().Add(setupLifetime), true); err != nil {
		return "", err
	}
	return s.Path("/setup#") + token, nil
}

// ResetAdmin runs Accounts.ResetAdmin with the password in passwordFile.
func (s *Server) ResetAdmin(ctx context.Context, login, passwordFile string) (identity.User, bool, error) {
	if login == "" || passwordFile == "" {
		return identity.User{}, false, errors.New("web: SCORIX_WEB_ADMIN_RESET=1 needs SCORIX_WEB_ADMIN_LOGIN and SCORIX_WEB_ADMIN_PASSWORD_FILE")
	}
	raw, err := os.ReadFile(passwordFile)
	if err != nil {
		return identity.User{}, false, err
	}
	return s.Accounts().ResetAdmin(ctx, login, strings.TrimRight(string(raw), "\r\n"))
}

func (s *Server) renderSetup(w http.ResponseWriter, r *http.Request, status int, msg, login string) {
	t := s.texts(r)
	minLen := s.minLen(r.Context(), "")
	fields := append([]field{{Name: "login", Type: "text", Label: t.Get("login"), Auto: "username", Required: true, Focus: true, Value: login}}, newPasswordFields(t, minLen)...)
	s.render(w, r, status, view{T: t, Title: t.Get("title_setup"), Intro: t.Get("setup_intro"), Error: msg,
		Action: s.Path("/setup"), Submit: t.Get("create"), Fields: fields, Hint: passwordHint(t, minLen), Token: true})
}

func (s *Server) setupPage(w http.ResponseWriter, r *http.Request) {
	if !s.opts.Local {
		http.NotFound(w, r)
		return
	}
	s.renderSetup(w, r, http.StatusOK, "", "")
}

func (s *Server) setupSubmit(w http.ResponseWriter, r *http.Request) {
	t := s.texts(r)
	login := strings.TrimSpace(r.PostFormValue("login"))
	if !s.formOK(r) {
		s.renderSetup(w, r, http.StatusForbidden, t.Get("expired_form"), login)
		return
	}
	acc := s.Accounts()
	dir, err := acc.dir()
	if err != nil || !s.opts.Local {
		http.NotFound(w, r)
		return
	}
	s.setupMu.Lock()
	defer s.setupMu.Unlock()
	key := pendingKey(sha256.Sum256([]byte(r.PostFormValue("token"))))
	if _, _, ok := loadPending[bool](r.Context(), s, kindSetup, key, false); !ok {
		s.render(w, r, http.StatusForbidden, view{T: t, Title: t.Get("title_setup"), Error: t.Get("setup_gone")})
		return
	}
	if n, err := dir.Count(r.Context()); err != nil {
		s.unavailable(w, r, t, err)
		return
	} else if n > 0 {
		s.dropPending(r.Context(), kindSetup, key)
		s.render(w, r, http.StatusForbidden, view{T: t, Title: t.Get("title_setup"), Error: t.Get("setup_gone")})
		return
	}
	if login == "" {
		s.renderSetup(w, r, http.StatusBadRequest, t.Get("login_required"), login)
		return
	}
	pw := r.PostFormValue("password")
	if pw != r.PostFormValue("repeat") {
		s.renderSetup(w, r, http.StatusBadRequest, t.Get("mismatch"), login)
		return
	}
	u, err := acc.Create(r.Context(), identity.User{Login: login}, pw, []string{s.adminRole()})
	if msg := s.passwordError(t, err, s.minLen(r.Context(), "")); msg != "" {
		s.renderSetup(w, r, http.StatusBadRequest, msg, login)
		return
	}
	if err != nil {
		s.unavailable(w, r, t, err)
		return
	}
	s.dropPending(r.Context(), kindSetup, key)
	observe.Log(r.Context()).Info("web: the first administrator was created", "user", u.ID)
	s.signIn(w, r, u, []string{"pwd"}, arrival{next: "/"})
}

func (s *Server) renderInvite(w http.ResponseWriter, r *http.Request, status int, msg string) {
	t := s.texts(r)
	s.render(w, r, status, view{T: t, Title: t.Get("title_invite"), Intro: t.Get("invite_intro"), Error: msg,
		Action: s.Path("/invite"), Submit: t.Get("create"), Fields: newPasswordFields(t, s.minLen(r.Context(), "")), Hint: passwordHint(t, s.minLen(r.Context(), "")), Token: true})
}

func (s *Server) invitePage(w http.ResponseWriter, r *http.Request) {
	if !s.opts.Local {
		http.NotFound(w, r)
		return
	}
	s.renderInvite(w, r, http.StatusOK, "")
}

func (s *Server) inviteSubmit(w http.ResponseWriter, r *http.Request) {
	t := s.texts(r)
	if !s.formOK(r) {
		s.renderInvite(w, r, http.StatusForbidden, t.Get("expired_form"))
		return
	}
	acc := s.Accounts()
	if _, err := acc.dir(); err != nil || !s.opts.Local {
		http.NotFound(w, r)
		return
	}
	pw := r.PostFormValue("password")
	if pw != r.PostFormValue("repeat") {
		s.renderInvite(w, r, http.StatusBadRequest, t.Get("mismatch"))
		return
	}
	u, err := acc.Accept(r.Context(), r.PostFormValue("token"), pw)
	if errors.Is(err, identity.ErrNoInvite) {
		s.render(w, r, http.StatusForbidden, view{T: t, Title: t.Get("title_invite"), Error: t.Get("invite_gone")})
		return
	}
	if msg := s.passwordError(t, err, s.minLen(r.Context(), "")); msg != "" {
		s.renderInvite(w, r, http.StatusBadRequest, msg)
		return
	}
	if err != nil {
		s.unavailable(w, r, t, err)
		return
	}
	if s.opts.LocalAllowed != nil && !s.opts.LocalAllowed(u) {
		http.Redirect(w, r, s.Path("/login"), http.StatusSeeOther)
		return
	}
	s.afterPassword(w, r, u, arrival{next: "/"})
}
