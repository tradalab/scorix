package auth

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"

	"github.com/tradalab/scorix/app"
	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/backend"
	"github.com/tradalab/scorix/auth/internal/web"
	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/pat"
	"github.com/tradalab/scorix/webtoken"
)

// Options is how the module signs people in. Store opens where it keeps sessions, users,
// factors, tokens, audit and grants, such as provider.New from identity/sqlstore/provider;
// nil keeps sessions in memory.
type Options struct {
	// Web is how web mode signs people in; nil reads it with WebFromEnv.
	Web   *WebAuth
	Store backend.Opener
	// Hooks lets the app refuse new users and receive security events, such as through
	// events.WebhookEvents; Events runs off the call path.
	Hooks *identity.Hooks
	// Mailer sends the sign-in links and codes of <prefix>/magic; with SCORIX_WEB_LOCAL=1 it turns
	// them on and then needs SCORIX_WEB_ORIGIN, the public origin the links point at.
	Mailer identity.Mailer
	// Mail rewords each mail Mailer sends; nil sends the built-in text. Kinds and data: auth.md.
	Mail MailFunc
	// Strings rewords the sign-in pages: language, such as "vi", to text key to text.
	Strings map[string]map[string]string
	// Pages is where the sign-in pages live, their languages and their look.
	Pages Pages
	// TokenPrefix starts every access token, so secret scanners can tell this app's; empty is "scx".
	TokenPrefix string
	// Lifetimes bounds links, codes and step-ups; zero fields keep DefaultLifetimes.
	Lifetimes Lifetimes
}

// Pages shapes the sign-in pages. Template replaces the page layout, an html/template given the
// data auth.md lists; CSS is appended to the built-in style and allowed by the page's CSP.
type Pages struct {
	// Prefix is the path every page, cookie and link lives under, such as "/account"; empty is "/auth".
	Prefix string
	// Locales holds <lang>.json files keyed as the built-in en.json, merged over the built-in en
	// and vi, under Strings.
	Locales fs.FS
	// Title names the app above each page; LogoURL is a path on this site or an https URL.
	Title, LogoURL, CSS, Template string
}

// MailFunc rewords one mail: data holds its values and the built-in subject and text. An empty
// subject or text keeps the built-in one; an error sends nothing.
type MailFunc = web.MailFunc

// The kinds of mail MailFunc is asked to reword.
const (
	MailMagicLink      = web.MailMagicLink
	MailPasswordReset  = web.MailPasswordReset
	MailSecurityNotice = web.MailSecurityNotice
)

// Module signs people in on the web and keeps their users, teams, sessions, tokens and grants.
// Set it with app.Options.Auth or (*app.App).UseAuth, on one App only.
type Module struct{ a *appAuth }

var (
	_ app.Auth         = (*Module)(nil)
	_ app.AuthPages    = (*Module)(nil)
	_ app.AuthSessions = (*Module)(nil)
	_ app.AuthWatcher  = (*Module)(nil)
	_ app.AuthStepUp   = (*Module)(nil)
	_ app.AuthAudit    = (*Module)(nil)
	_ app.AuthAdmin    = (*Module)(nil)
	_ app.AuthServer   = (*Module)(nil)
	_ app.AuthEnv      = (*Module)(nil)
	_ app.WebOrigins   = (*Module)(nil)
	_ app.SignInPage   = (*Module)(nil)
)

// SeamVersion is the app.AuthSeamVersion this module was written against.
func (b *Module) SeamVersion() int { return 2 }

// EnvNames are the SCORIX_WEB_* variables the module reads.
func (b *Module) EnvNames() []string { return slices.Clone(envNames) }

var envNames = []string{
	"SCORIX_WEB_ADMIN_LOGIN", "SCORIX_WEB_ADMIN_PASSWORD_FILE", "SCORIX_WEB_COOKIE_NAME", "SCORIX_WEB_DORMANT_DAYS", "SCORIX_WEB_EXPIRY_NOTICE_DAYS",
	"SCORIX_WEB_HTPASSWD", "SCORIX_WEB_LOCAL", "SCORIX_WEB_LOCAL_ADMIN_ONLY", "SCORIX_WEB_MFA_ACR", "SCORIX_WEB_MFA_REQUIRED",
	"SCORIX_WEB_OIDC_*", "SCORIX_WEB_ORIGIN", "SCORIX_WEB_PASSKEY_ORIGINS", "SCORIX_WEB_PASSKEY_RPID", "SCORIX_WEB_PASSKEYS",
	"SCORIX_WEB_PEERS", "SCORIX_WEB_PROXY_AUDIENCE", "SCORIX_WEB_PROXY_HEADER", "SCORIX_WEB_PROXY_ISSUER",
	"SCORIX_WEB_PROXY_JWKS_URL", "SCORIX_WEB_PROXY_PRESET", "SCORIX_WEB_PROXY_USER_CLAIM", "SCORIX_WEB_ROLES",
	"SCORIX_WEB_ROLES_CLAIM", "SCORIX_WEB_SESSION_ABSOLUTE", "SCORIX_WEB_SESSION_IDLE", "SCORIX_WEB_SESSIONS",
	"SCORIX_WEB_SET_AUDIENCE", "SCORIX_WEB_SET_ISSUER", "SCORIX_WEB_SET_KEY_FILE", "SCORIX_WEB_SET_KID", "SCORIX_WEB_SET_URL",
	"SCORIX_WEB_TEMP_PASSWORD_TTL", "SCORIX_WEB_TRUSTED_HEADER", "SCORIX_WEB_INVITE_TTL", "SCORIX_WEB_RESET_TTL",
	"SCORIX_WEB_PASSWORD_MIN", "SCORIX_WEB_PASSWORD_MIN_MFA", "SCORIX_WEB_PASSWORD_WORDS", "SCORIX_WEB_MFA_SESSION_IDLE", "SCORIX_WEB_MFA_SESSION_ABSOLUTE",
	"SCORIX_WEB_ADMIN_RESET",
}

var errAttached = errors.New("scorix auth: this Module is already attached to an App; call auth.New for each App")

// New returns a Module that signs people in as o says.
func New(o Options) *Module { return &Module{a: &appAuth{opts: o}} }

type appAuth struct {
	*app.App
	opts    Options
	host    app.AuthHost
	once    sync.Once
	w       *webAuth
	bg      background
	targets map[string]bool

	auditTargets map[string]auditResolver
}

func (a *appAuth) declaredRoles() ([]authz.Role, string) { return a.host.Roles, a.host.Superuser }

func (b *Module) Attach(a *app.App, h app.AuthHost) error {
	if b.a.App != nil {
		return errAttached
	}
	b.a.App, b.a.host = a, h
	b.a.registerSessionCommands()
	b.a.registerNoticeCommands()
	b.a.registerUserCommands()
	b.a.registerAccessCommands()
	return nil
}

// Directory reads the app's users and teams; it is nil before the app starts and when it keeps
// no users (SCORIX_WEB_LOCAL unset).
func (b *Module) Directory() Directory { return b.a.Directory() }

func (b *Module) Prepare() (bool, bool, error) {
	b.a.prepareWebSessions()
	w := b.a.web()
	return w.guarded, w.people, w.err
}

func (b *Module) Open(ctx context.Context, serve bool) (app.AuthzParts, error) {
	a := b.a
	w := a.web()
	if serve {
		a.openWebSessions(ctx)
	}
	if w.err != nil {
		return app.AuthzParts{}, w.err
	}
	parts := app.AuthzParts{Claims: w.claimRoles != nil, Allowed: mfaAtGate(w.cfg.MFARequired, w.cfg.mfaACR()),
		Engine: w.engine, Subject: w.subject}
	if parts.Engine == nil && serve && w.claimRoles != nil && b.a.host.Engine == nil && !b.a.host.Policy {
		roles, _ := a.declaredRoles()
		parts.Engine = authz.NewClaimEngine(roles, authz.RoleSource(w.claimRoles))
	}
	if parts.Subject == nil && w.claimRoles != nil {
		parts.Subject = authz.ClaimSubject(authz.RoleSource(w.claimRoles))
	}
	if w.bus != nil {
		parts.Bus = w.bus
	}
	return parts, nil
}

func (b *Module) Caller(r *http.Request) (context.Context, bool, error) {
	w := b.a.web()
	if w.err != nil {
		return nil, false, w.err
	}
	ctx := r.Context()
	if !w.guarded {
		return kernel.WithPrincipal(ctx, app.LocalPrincipal()), false, nil
	}
	authed, err := w.chain.Authenticate(ctx, kernel.Call{Header: r.Header, Peer: r.RemoteAddr, Secure: web.Secure(r)})
	if err == nil {
		return withOrigin(authed, r), false, nil
	}
	if w.token.inQuery(r) {
		return withOrigin(kernel.WithPrincipal(ctx, webtoken.Principal), r), true, nil
	}
	return nil, false, err
}

func (b *Module) Mount(mux *http.ServeMux) {
	if l := b.a.web().login; l != nil {
		l.Register(mux)
	}
}

func (b *Module) Refuse(w http.ResponseWriter, r *http.Request, _ error) bool {
	navigates := r.Method == http.MethodGet && (r.Header.Get("Sec-Fetch-Mode") == "navigate" || strings.Contains(r.Header.Get("Accept"), "text/html"))
	web := b.a.web()
	if web.login == nil || !navigates || web.err != nil {
		return false
	}
	http.Redirect(w, r, web.login.Path("/login?next=")+url.QueryEscape(r.URL.RequestURI()), http.StatusFound)
	return true
}

// SignInPath is the path of the sign-in page, which sys:auth:me reports as sign_in; "" when
// the app shows none.
func (b *Module) SignInPath() string {
	if l := b.a.web().login; l != nil {
		return l.Path("/login")
	}
	return ""
}

// WebOrigins are the public origins web sign-in is configured with: SCORIX_WEB_ORIGIN, the
// passkey origins and the origins of the IdP redirect URLs; web mode answers their host names.
func (b *Module) WebOrigins() []string {
	w := b.a.web()
	var out []string
	if o, err := originOf(w.cfg.Origin); w.cfg.Origin != "" && err == nil {
		out = append(out, o)
	}
	if w.passkeys != nil {
		out = append(out, w.passkeys.origins...)
	}
	for _, p := range w.cfg.Providers {
		if u, err := url.Parse(p.RedirectURL); p.RedirectURL != "" && err == nil && u.Host != "" {
			out = append(out, u.Scheme+"://"+u.Host)
		}
	}
	return out
}

func (b *Module) StartSession(w http.ResponseWriter, r *http.Request, who context.Context) error {
	return b.a.startWebSession(w, r, who)
}

func (b *Module) Watch(r *http.Request, done <-chan struct{}, end func()) func() bool {
	return b.a.watchWebSession(r, done, end)
}

func (b *Module) StepUp(ctx context.Context, fe *fault.Error) *fault.Error {
	login := b.a.web().login
	if login == nil {
		return fe
	}
	_, aged := fe.Details["max_age"]
	acr, _ := fe.Details["acr"].(string)
	if login.Local() && (aged || acr != "") {
		if p, ok := kernel.PrincipalFrom(ctx); ok && p.Kind == kernel.User {
			if here, err := login.Confirmable(ctx, p.ID, acr); err == nil && here {
				path := login.Path("/confirm")
				if acr != "" {
					path += "?" + url.Values{"acr": {acr}}.Encode()
				}
				return fe.With("login", path).With("confirm", true)
			}
		}
		if acr == "" && !login.Providers() {
			return fe.With("login", login.Path("/confirm"))
		}
	}
	if !login.Providers() {
		return fe
	}
	q := url.Values{}
	if aged {
		q.Set("max_age", "0")
	}
	if acr != "" {
		q.Set("acr_values", acr)
	}
	return fe.With("login", login.Path("/login?")+q.Encode()).With("confirm", false)
}

func (b *Module) Audit(ctx context.Context, rec kernel.Audit) bool {
	log := b.a.web().auditLog
	if log == nil {
		return false
	}
	log.Record(ctx, rec)
	return true
}

func (b *Module) Denied(ctx context.Context, p kernel.Principal, procedure, permission string, res kernel.Resource) {
	b.a.emitEvent(ctx, identity.EventAccessDenied, p, map[string]any{"procedure": procedure, "permission": permission, "resource": res.Type + ":" + res.ID})
}

func (b *Module) Serve(ctx context.Context, addr string) error {
	a := b.a
	a.announceFirstAdmin(addr)
	if err := a.web().err; err != nil {
		return err
	}
	a.bg.sweep(ctx, func(ctx context.Context) { a.sweepWebSessions(ctx, sweepWebSessionsEvery) })
	a.bg.sweep(ctx, func(ctx context.Context) { a.sweepAudit(ctx, sweepAuditEvery) })
	a.bg.sweep(ctx, func(ctx context.Context) { a.sweepExpired(ctx, sweepAuditEvery) })
	a.bg.sweep(ctx, func(ctx context.Context) { a.disableInactive(ctx, disableInactiveEvery) })
	a.bg.sweep(ctx, func(ctx context.Context) { a.warnExpiry(ctx, warnExpiryEvery) })
	return nil
}

func (b *Module) Admin(ctx context.Context, words []string, cio app.AdminIO) int {
	return b.a.runAdminWith(ctx, words, cio)
}

func (b *Module) Close() {
	b.a.bg.close(closeGrace, closeAbort)
	b.a.releaseWebUsers()
}

const defaultTokenPrefix = "scx"

func (a *appAuth) tokenPrefix() string {
	if a.opts.TokenPrefix != "" {
		return a.opts.TokenPrefix
	}
	return defaultTokenPrefix
}

func (a *appAuth) checkTokenPrefix() error {
	p := a.opts.TokenPrefix
	if p == "" {
		return nil
	}
	ok := len(p) >= 2 && len(p) <= 16 && p[0] >= 'a' && p[0] <= 'z'
	for _, r := range p {
		ok = ok && (r >= 'a' && r <= 'z' || r >= '0' && r <= '9')
	}
	if !ok {
		return fmt.Errorf("scorix: auth.Options.TokenPrefix is %q; use 2 to 16 lowercase letters and digits, starting with a letter", p)
	}
	return nil
}

func (a *appAuth) firstAdminRole() string {
	roles, super := a.declaredRoles()
	if super != "" {
		return super
	}
	for _, r := range roles {
		if slices.Contains(r.Permissions, app.PermUsersManage) && slices.Contains(r.Permissions, app.PermRolesGrant) {
			return r.Name
		}
	}
	return app.DefaultAdminRole().Name
}

func mfaAtGate(entries []string, acr string) func(context.Context, authz.Decision) error {
	required, interactive := mfaRoles(entries)
	if len(required) == 0 {
		return nil
	}
	return func(ctx context.Context, d authz.Decision) error {
		role, _ := d.Context["role"].(string)
		if super, ok := d.Context["superuser"].(string); ok {
			role = super
		}
		if role == "" || !slices.Contains(required, role) {
			return nil
		}
		if p, _ := kernel.PrincipalFrom(ctx); p.Kind == kernel.Service {
			return nil
		}
		if _, token := pat.ScopesFrom(ctx); token && slices.Contains(interactive, role) {
			return nil
		}
		info, _ := kernel.AuthInfoFrom(ctx)
		if kernel.AtDevice(ctx) || info.Satisfies(acr) {
			return nil
		}
		return fault.Errorf(fault.CodeStepUp, "this call is allowed through role %s, which needs a sign-in of %s (SCORIX_WEB_MFA_REQUIRED)", role, acr).
			With("acr", acr).With("role", role)
	}
}

const interactiveOnly = ":interactive"

func mfaRoles(entries []string) (required, interactive []string) {
	for _, e := range entries {
		role, only := strings.CutSuffix(e, interactiveOnly)
		required = append(required, role)
		if only {
			interactive = append(interactive, role)
		}
	}
	return required, interactive
}

func (a *appAuth) forgetDecisions() {
	if az := a.Authz(); az != nil {
		az.Forget()
	}
}

var errNoWriter = errors.New("this authorization engine keeps no resource grants")
