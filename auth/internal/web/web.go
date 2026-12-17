// Package web serves the server-rendered sign-in pages under a prefix, /auth/ by default: a password form for local
// or htpasswd users, one button per OpenID Provider, the first-admin setup link, invites,
// re-confirmation and a forced password change, in the browser's language.
package web

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"html/template"
	"io/fs"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/password"
	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/kernel"
)

// Options configure a Server. Local shows the password form over Directory, which may be set
// later with Attach; Htpasswd shows it over that file instead. LocalAllowed, when set, refuses
// a local sign-in it returns false for, with the same answer as a wrong password.
type Options struct {
	// Go runs fn, such as sending a mail, on a goroutine its owner joins when it closes, with a
	// ctx that outlives the request; nil runs it on a plain goroutine.
	Go           func(ctx context.Context, fn func(context.Context))
	Sessions     *identity.Sessions
	Local        bool
	Directory    identity.AccountStore
	Htpasswd     *Basic
	LocalAllowed func(identity.User) bool
	Providers    []Provider
	Policy       password.Policy
	ClientIP     ClientIP
	Strings      map[string]map[string]string
	Now          func() time.Time
	Forget       func(userID string)
	// AdminRole is the role the first administrator gets and the last holder of which stays; New
	// refuses it empty.
	AdminRole string
	Hooks     *identity.Hooks
	// Guard decides who may change which account, team, binding or grant.
	Guard Guard
	// Lifetimes are how long invites, reset and sign-in links and TOTP enrolments stay valid.
	Lifetimes Lifetimes
	// SingleFactorMin raises the shortest password of a user with no second factor.
	SingleFactorMin int
	// SignedIn runs after each new session starts, on the request's goroutine.
	SignedIn func(ctx context.Context, s identity.Session)
	// Changed runs after roles, teams or grants change, such as to drop cached decisions.
	Changed func()
	// TempPasswordTTL is how long a password set with MustChange signs in; 0 is 72 hours.
	TempPasswordTTL time.Duration
	// MFAIssuer names the app in authenticator apps; MFAACR is the acr of a sign-in with a second
	// factor, "mfa" when empty. A user holding a role in MFARequired must enrol before signing in.
	MFAIssuer   string
	MFAACR      string
	MFARequired []string
	// Mailer, with Local and Origin set, offers a sign-in link and code by email at /auth/magic
	// and a forgot-password link at /auth/forgot, and tells users when a credential changes.
	// Origin is the public scheme://host[:port] the link points at, never taken from a request.
	Mailer identity.Mailer
	Origin string
	// Breaches, when set, refuses a new password found in a breach; an unreachable checker
	// lets the password through with a warning in the log.
	Breaches password.Breaches
	// Pending keeps unfinished sign-in steps; nil keeps them in this process only, so a second
	// replica needs a shared store such as identity/sqlstore.NewPending.
	Pending identity.PendingStore
	// Cookies names the session, CSRF and sign-in cookies; give each app on a host its own.
	Cookies Cookies
	// Prefix is the path every page lives under, such as "/auth"; empty is DefaultPrefix.
	Prefix string
	// Locales holds <lang>.json files merged over the built-in languages, before Strings.
	Locales fs.FS
	// Brand names and styles the pages.
	Brand Brand
	// Mail rewords a mail before it is sent; nil sends the built-in text.
	Mail MailFunc
}

// DefaultPrefix is where the pages live when Options.Prefix is empty.
const DefaultPrefix = "/auth"

// Server is the sign-in pages of one site.
type Server struct {
	opts      Options
	catalog   catalog
	providers []*provider
	prefix    string
	page      *template.Template
	style     string
	csp       string
	brand     brandView

	mu      sync.RWMutex
	dir     identity.AccountStore
	extra   identity.Stores
	grants  authz.Writer
	pend    identity.PendingStore
	setupMu sync.Mutex

	rp identity.WebAuthn
}

const (
	pendingTimeout = 10 * time.Minute
	recommendLen   = 15
)

// New checks o and builds the Server; it reaches no OpenID Provider until the first sign-in.
func New(o Options) (*Server, error) {
	if o.Sessions == nil {
		return nil, errors.New("web: Options.Sessions is required")
	}
	if o.Local && o.Htpasswd != nil {
		return nil, errors.New("web: set SCORIX_WEB_LOCAL or SCORIX_WEB_HTPASSWD, not both")
	}
	prefix, err := checkPrefix(o.Prefix)
	if err != nil {
		return nil, err
	}
	c, err := newCatalog(o.Locales, o.Strings)
	if err != nil {
		return nil, err
	}
	s := &Server{opts: o, catalog: c, dir: o.Directory, prefix: prefix}
	if err := s.dress(o.Brand); err != nil {
		return nil, err
	}
	s.pend = newPendingStore(s)
	seen := map[string]bool{}
	for _, p := range o.Providers {
		pr, err := newProvider(p)
		if err != nil {
			return nil, err
		}
		if seen[pr.cfg.Name] {
			return nil, errors.New("web: two OpenID Providers are named " + strconv.Quote(pr.cfg.Name))
		}
		seen[pr.cfg.Name] = true
		s.providers = append(s.providers, pr)
	}
	if o.AdminRole == "" {
		return nil, errors.New("web: Options.AdminRole names the app's administrator role and is required")
	}
	return s, nil
}

// Attach gives the Server the directory local users, invites and OIDC accounts live in.
func (s *Server) Attach(dir identity.AccountStore) {
	s.mu.Lock()
	s.dir = dir
	s.mu.Unlock()
}

// AttachStores gives the Server the teams, role bindings, second factors, tokens and grants
// kept beside the directory: roles become role bindings and sign-ins may ask for a second factor.
func (s *Server) AttachStores(st identity.Stores, grants authz.Writer) {
	s.mu.Lock()
	s.extra, s.grants = st, grants
	if st.Pending != nil {
		s.pend = st.Pending
	}
	s.mu.Unlock()
}

func (s *Server) directory() identity.AccountStore {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.dir
}

func (s *Server) attached() (identity.Stores, authz.Writer) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.extra, s.grants
}

// Accounts changes users in the attached directory under the Server's policy and sessions.
func (s *Server) Accounts() *Accounts {
	st, grants := s.attached()
	acc := NewAccounts(s.opts, s.directory(), st, grants)
	acc.SecondFactor = s.hasSecondFactor
	acc.Notify = s.notify
	return acc
}

func (s *Server) hasSecondFactor(ctx context.Context, userID string) (bool, error) {
	if st, _ := s.attached(); st.MFA != nil {
		_, err := st.MFA.Factor(ctx, userID, identity.FactorTOTP)
		if err == nil || !errors.Is(err, identity.ErrNoFactor) {
			return err == nil, err
		}
	}
	return s.hasPasskeys(ctx, userID)
}

// MFA checks second factor codes against the attached store, throttled like sign-ins; nil
// when no second factors are kept.
func (s *Server) MFA() *identity.MFA {
	st, _ := s.attached()
	th, ok := s.throttler()
	if st.MFA == nil || !ok {
		return nil
	}
	return &identity.MFA{Store: st.MFA, Throttle: th, Now: s.opts.Now}
}

func (s *Server) adminRole() string { return s.opts.AdminRole }

func (s *Server) acr() string {
	if s.opts.MFAACR != "" {
		return s.opts.MFAACR
	}
	return "mfa"
}

// Local reports whether the password form is shown.
func (s *Server) Local() bool { return s.opts.Local || s.opts.Htpasswd != nil }

// Providers reports whether an OpenID Provider signs people in, so it can be asked to step up.
func (s *Server) Providers() bool { return len(s.providers) > 0 }

func (s *Server) now() time.Time {
	if s.opts.Now != nil {
		return s.opts.Now()
	}
	return time.Now()
}

func (s *Server) stores() (identity.UserStore, identity.CredentialStore) {
	if s.opts.Htpasswd != nil {
		return s.opts.Htpasswd, s.opts.Htpasswd
	}
	if d := s.directory(); d != nil && s.opts.Local {
		return d, d
	}
	return nil, nil
}

// Register mounts every page on mux under the prefix.
func (s *Server) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET "+s.Path("/login"), s.loginPage)
	mux.HandleFunc("POST "+s.Path("/login"), s.loginSubmit)
	mux.HandleFunc("GET "+s.Path(callbackPath), s.callback)
	mux.HandleFunc("GET "+s.Path("/logout"), s.logoutPage)
	mux.HandleFunc("POST "+s.Path("/logout"), s.logout)
	mux.HandleFunc("POST "+s.Path("/backchannel-logout"), s.backchannel)
	mux.HandleFunc("GET "+s.Path("/setup"), s.setupPage)
	mux.HandleFunc("POST "+s.Path("/setup"), s.setupSubmit)
	mux.HandleFunc("GET "+s.Path("/invite"), s.invitePage)
	mux.HandleFunc("POST "+s.Path("/invite"), s.inviteSubmit)
	mux.HandleFunc("GET "+s.Path("/confirm"), s.confirmPage)
	mux.HandleFunc("POST "+s.Path("/confirm"), s.confirmSubmit)
	mux.HandleFunc("POST "+s.Path(confirmPasskeyPath+"/begin"), s.confirmPasskeyBegin)
	mux.HandleFunc("POST "+s.Path(confirmPasskeyPath+"/finish"), s.confirmPasskeyFinish)
	mux.HandleFunc("GET "+s.Path("/password"), s.passwordPage)
	mux.HandleFunc("POST "+s.Path("/password"), s.passwordSubmit)
	mux.HandleFunc("GET "+s.Path("/mfa"), s.mfaPage)
	mux.HandleFunc("POST "+s.Path("/mfa"), s.mfaSubmit)
	mux.HandleFunc("GET "+s.Path("/mfa/enroll"), s.enrollPage)
	mux.HandleFunc("POST "+s.Path("/mfa/enroll"), s.enrollSubmit)
	mux.HandleFunc("GET "+s.Path("/page.js"), s.pageScript)
	mux.HandleFunc("GET "+s.Path("/mfa/passkey"), s.passkeyStepPage)
	mux.HandleFunc("POST "+s.Path("/passkey/begin"), s.passkeyBegin)
	mux.HandleFunc("POST "+s.Path("/passkey/finish"), s.passkeyFinish)
	mux.HandleFunc("GET "+s.Path("/passkey/register"), s.registerPage)
	mux.HandleFunc("POST "+s.Path("/passkey/register/begin"), s.registerBegin)
	mux.HandleFunc("POST "+s.Path("/passkey/register/finish"), s.registerFinish)
	mux.HandleFunc("GET "+s.Path("/magic"), s.magicPage)
	mux.HandleFunc("POST "+s.Path("/magic"), s.magicSubmit)
	mux.HandleFunc("GET "+s.Path("/forgot"), s.forgotPage)
	mux.HandleFunc("POST "+s.Path("/forgot"), s.forgotSubmit)
	mux.HandleFunc("GET "+s.Path(resetPath), s.resetPage)
	mux.HandleFunc("POST "+s.Path(resetPath), s.resetSubmit)
	s.registerLink(mux)
}

//go:embed page.html
var pageSource string

//go:embed page.css
var pageStyle string

const fragmentScript = `var t=document.getElementById("token"),h=location.hash.slice(1);if(t&&h){t.value=decodeURIComponent(h);history.replaceState(null,"",location.pathname+location.search)}`

func cspHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
}

type field struct {
	Name, Type, Label, Auto, Value string
	Required, Focus                bool
	Min                            int
}

type button struct {
	Label, URL string
}

type passkeyUI struct {
	Label, Begin, Finish, Unsupported, Cancelled, NameLabel string
	Named                                                   bool
}

type view struct {
	T         texts
	Title     string
	Intro     string
	Error     string
	Hint      string
	Action    string
	Submit    string
	Fields    []field
	Providers []button
	Hidden    []field
	QR        template.URL
	Lines     []string
	Continue  *button
	Links     []button
	Passkey   *passkeyUI
	Magic     bool
	Token     bool
	Next      string
	CSRF      string
	Style     template.CSS
	Script    template.JS
	Prefix    string
	Brand     brandView
}

func (s *Server) texts(r *http.Request) texts {
	if lang, ok := s.catalog.best(s.userLocale(r)); ok {
		return s.catalog.texts(lang)
	}
	return s.catalog.texts(s.catalog.pick(r.Header.Get("Accept-Language")))
}

func (s *Server) userLocale(r *http.Request) string {
	dir := s.directory()
	if dir == nil {
		return ""
	}
	userID := ""
	if _, p, ok := s.pending(r); ok {
		userID = p.userID
	} else if secret := s.opts.Cookies.Of(r); secret != "" && s.opts.Sessions.Store != nil {
		if sess, err := s.opts.Sessions.Store.Get(r.Context(), identity.IDOf(secret)); err == nil && sess.Principal.Kind == kernel.User {
			userID = sess.Principal.ID
		}
	}
	if userID == "" {
		return ""
	}
	u, err := dir.Get(r.Context(), userID)
	if err != nil {
		return ""
	}
	return u.Locale
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, status int, v view) {
	var raw [24]byte
	_, _ = rand.Read(raw[:])
	token := base64.RawURLEncoding.EncodeToString(raw[:])
	http.SetCookie(w, &http.Cookie{Name: s.cookie(r, csrfCookie), Value: token, Path: s.cookiePath(), HttpOnly: true, Secure: secure(r), SameSite: http.SameSiteStrictMode})
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Security-Policy", s.csp)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
	h.Set("Referrer-Policy", s.referrerPolicy(r))
	h.Set("Content-Language", v.T.lang)
	w.WriteHeader(status)
	v.CSRF, v.Next = token, LocalPath(v.Next)
	v.Style, v.Script = template.CSS(s.style), template.JS(fragmentScript)
	v.Prefix, v.Brand = s.prefix, s.brand
	if err := s.page.Execute(w, v); err != nil {
		logf(r.Context(), "web: the page template failed", "err", err)
	}
}

const callbackPath = "/callback"

func (s *Server) referrerPolicy(r *http.Request) string {
	if r.URL.Path == s.Path(callbackPath) || r.URL.Path == s.Path(resetPath) {
		return "no-referrer"
	}
	return "same-origin"
}

func (s *Server) formOK(r *http.Request) bool {
	c, err := r.Cookie(s.cookie(r, csrfCookie))
	return SameOrigin(r) && err == nil && c.Value != "" && subtle.ConstantTimeCompare([]byte(c.Value), []byte(r.PostFormValue("csrf"))) == 1
}

func (s *Server) unavailable(w http.ResponseWriter, r *http.Request, t texts, err error) {
	if err != nil {
		logf(r.Context(), "web: sign-in is unavailable", "err", err)
	}
	s.render(w, r, http.StatusServiceUnavailable, view{T: t, Title: t.Get("title_login"), Error: t.Get("unavailable")})
}

func (s *Server) passwordError(t texts, err error, minLen int) string {
	switch {
	case errors.Is(err, password.ErrTooShort):
		return t.Get("too_short", "min", strconv.Itoa(minLen))
	case errors.Is(err, password.ErrTooLong):
		return t.Get("too_long", "max", strconv.Itoa(s.maxLen()))
	case errors.Is(err, password.ErrCommon):
		return t.Get("common")
	case errors.Is(err, password.ErrPersonal):
		return t.Get("personal")
	case errors.Is(err, password.ErrBreached):
		return t.Get("breached")
	case errors.Is(err, identity.ErrLoginTaken):
		return t.Get("login_taken")
	}
	return ""
}

func (s *Server) minLen(ctx context.Context, userID string) int {
	p, err := s.Accounts().PasswordPolicy(ctx, userID)
	if err != nil {
		return max(s.opts.Policy.MinLen(), password.SingleFactorMin)
	}
	return p.MinLen()
}

func (s *Server) maxLen() int {
	if s.opts.Policy.Max <= 0 {
		return 128
	}
	return max(s.opts.Policy.Max, 64)
}

func newPasswordFields(t texts, minLen int) []field {
	return []field{
		{Name: "password", Type: "password", Label: t.Get("new_password"), Auto: "new-password", Required: true, Min: minLen},
		{Name: "repeat", Type: "password", Label: t.Get("repeat_password"), Auto: "new-password", Required: true, Min: minLen},
	}
}

func passwordHint(t texts, minLen int) string {
	return t.Get("password_hint", "min", strconv.Itoa(minLen), "recommend", strconv.Itoa(max(recommendLen, minLen)))
}

type arrival struct {
	next string
	link *oidcSignIn
}

func (s *Server) signIn(w http.ResponseWriter, r *http.Request, u identity.User, amr []string, to arrival) {
	if err := s.startSignIn(w, r, u, amr, to.link); err != nil {
		s.signInFailed(w, r, err)
		return
	}
	http.Redirect(w, r, LocalPath(to.next), http.StatusSeeOther)
}

func (s *Server) signInFailed(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, errLinkTaken) {
		s.renderLogin(w, r, http.StatusConflict, s.texts(r).Get("pending_gone"), "")
		return
	}
	s.unavailable(w, r, s.texts(r), err)
}

func multiFactor(amr []string) bool {
	return slices.ContainsFunc(amr, func(m string) bool { return m == "otp" || m == amrHardwareKey || m == amrSoftwareKey })
}

func (s *Server) startSignIn(w http.ResponseWriter, r *http.Request, u identity.User, amr []string, link *oidcSignIn) error {
	if u.Kind == identity.Service {
		return ErrServiceAccount
	}
	info := kernel.AuthInfo{Amr: amr, AuthTime: s.now()}
	if multiFactor(amr) {
		info.Acr = s.acr()
	}
	if link != nil {
		return s.linkSignIn(w, r, u, info, *link)
	}
	groups, err := s.groupsOf(r.Context(), u)
	if err != nil {
		return err
	}
	s.signedIn(r, u.ID)
	secret, err := s.startSession(r, identity.Session{
		Principal: kernel.Principal{Kind: kernel.User, ID: u.ID},
		Info:      info,
		Groups:    groups,
		IP:        s.opts.ClientIP.Of(r),
		UserAgent: r.UserAgent(),
	})
	if err != nil {
		return err
	}
	s.opts.Cookies.Set(w, r, secret)
	s.emit(r, identity.EventSignInSucceeded, u.ID, map[string]any{"amr": amr})
	return nil
}

func (s *Server) signedIn(r *http.Request, userID string) {
	dir := s.directory()
	if dir == nil || !s.opts.Local {
		return
	}
	if err := dir.SetLastSignIn(r.Context(), userID, s.now()); err != nil && !errors.Is(err, identity.ErrNoUser) {
		logf(r.Context(), "web: the last sign-in time was not stored", "user", userID, "err", err)
	}
	if s.opts.Forget != nil {
		s.opts.Forget(userID)
	}
}

func (s *Server) emit(r *http.Request, typ, userID string, data map[string]any) {
	if data == nil {
		data = map[string]any{}
	}
	if ip := s.opts.ClientIP.Of(r); ip != "" {
		data["ip"] = ip
	}
	if ua := r.UserAgent(); ua != "" {
		data["user_agent"] = ua
	}
	if login, typed := data["login"].(string); typed && userID == "" && (typ == identity.EventSignInFailed || typ == identity.EventSignInThrottled) {
		delete(data, "login")
		data["login_hash"] = unknownLoginHash(login)
	}
	actor := kernel.Principal{}
	if userID != "" && typ != identity.EventSignInFailed && typ != identity.EventSignInThrottled {
		actor = kernel.Principal{Kind: kernel.User, ID: userID}
	}
	s.opts.Hooks.Emit(r.Context(), identity.Event{Type: typ, Actor: actor, User: userID, At: s.now(), Data: data})
}

func (s *Server) groupsOf(ctx context.Context, u identity.User) ([]string, error) {
	if s.opts.Htpasswd != nil && u.Source == "htpasswd" {
		return s.opts.Htpasswd.GroupsOf(ctx, u.ID)
	}
	return nil, nil
}

var unknownLoginKey = func() []byte {
	k := make([]byte, 32)
	_, _ = rand.Read(k)
	return k
}()

func unknownLoginHash(login string) string {
	mac := hmac.New(sha256.New, unknownLoginKey)
	mac.Write([]byte(strings.ToLower(login)))
	return hex.EncodeToString(mac.Sum(nil)[:8])
}

func (s *Server) detach(ctx context.Context, fn func(context.Context)) {
	if s.opts.Go != nil {
		s.opts.Go(ctx, fn)
		return
	}
	go fn(context.WithoutCancel(ctx))
}
