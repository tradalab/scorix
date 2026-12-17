package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"

	"connectrpc.com/connect"

	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/internal/atdevice"
	"github.com/tradalab/scorix/kernel"
)

// SignInPage is an Auth that serves a sign-in page; sys:auth:me reports SignInPath to a web
// caller as sign_in, so a shell need not know where the page lives.
type SignInPage interface {
	SignInPath() string
}

// AuthSeamVersion is the version of the contract between the App and an Auth. An Auth whose
// SeamVersion differs is refused when it is attached.
const AuthSeamVersion = 2

// Auth signs web callers in; the App asks it at each step of web mode. Options.Auth or UseAuth
// sets one; with neither, WebToken alone gates web mode. AuthPages, AuthSessions, AuthWatcher,
// AuthStepUp, AuthAudit, AuthAdmin, AuthServer and AuthEnv add what an Auth may also do.
type Auth interface {
	// SeamVersion is the AuthSeamVersion the Auth was written against, as a literal.
	SeamVersion() int
	// Attach runs once inside New or UseAuth, before any call; it may register commands.
	Attach(a *App, h AuthHost) error
	// Prepare runs before the modules start: guarded says some sign-in stands in front of
	// web mode, people that more than one person may sign in.
	Prepare() (guarded, people bool, err error)
	// Open runs after the modules start, serve false for the desktop, and returns what the
	// App builds its Authorizer from.
	Open(ctx context.Context, serve bool) (AuthzParts, error)
	// Caller signs in one web request, whose context already carries the via; fresh says it
	// came with a one-time credential that AuthSessions turns into a session. A context with
	// no principal is refused as a misconfigured Auth; any device mark on it is dropped.
	Caller(r *http.Request) (ctx context.Context, fresh bool, err error)
	Close()
}

// AuthPages is an Auth that serves pages of its own under web mode.
type AuthPages interface {
	Mount(mux *http.ServeMux)
	// Refuse may answer a refused page load itself, such as with a redirect to sign in,
	// and reports whether it did.
	Refuse(w http.ResponseWriter, r *http.Request, err error) bool
}

// AuthSessions is an Auth that turns a one-time credential into a session; an Auth whose
// Caller reports fresh without it gets a 500.
type AuthSessions interface {
	StartSession(w http.ResponseWriter, r *http.Request, who context.Context) error
}

// AuthWatcher is an Auth that follows the session behind a socket: it calls end once when the
// session ends, and touch is asked before each message, false closing the socket. r's context
// names the Principal the socket opened as.
type AuthWatcher interface {
	Watch(r *http.Request, done <-chan struct{}, end func()) (touch func() bool)
}

// AuthStepUp is an Auth that tells a web page where to sign in again: StepUp returns fe, or
// fe with a "login" detail, never nil.
type AuthStepUp interface {
	StepUp(ctx context.Context, fe *fault.Error) *fault.Error
}

// AuthAudit is an Auth that keeps audit records and hears of denied calls; Audit reports
// whether it kept rec, which spares the App's audit log line.
type AuthAudit interface {
	Audit(ctx context.Context, rec kernel.Audit) (logged bool)
	Denied(ctx context.Context, p kernel.Principal, procedure, permission string, res kernel.Resource)
}

// AuthAdmin is an Auth that runs the "admin" command line and returns its exit code.
type AuthAdmin interface {
	Admin(ctx context.Context, words []string, cio AdminIO) int
}

// AuthServer is an Auth with work to run once web mode listens; it stops with ctx, and an
// error stops RunWeb.
type AuthServer interface {
	Serve(ctx context.Context, addr string) error
}

// AuthEnv is an Auth that reads SCORIX_WEB_* variables: EnvNames lists them, a trailing "*"
// standing for any suffix. Web mode refuses to start with one set that neither it nor the
// Auth reads.
type AuthEnv interface {
	EnvNames() []string
}

// AuthzParts is what an Auth adds to the App's Authorizer. Engine counts only when
// Options.Authz.Engine is nil; Claims says roles come from sign-in claims.
type AuthzParts struct {
	Engine  authz.Engine
	Subject authz.SubjectFunc
	Allowed func(context.Context, authz.Decision) error
	Bus     authz.Bus
	Claims  bool
}

// AuthHost is what the App tells an Auth about itself. Roles and Superuser are the declared
// ones, the built-in admin role when the app declares none; Audit records like Options.Audit.
// With Engine set or Policy true the Auth must return no AuthzParts.Engine.
type AuthHost struct {
	Service, Title, WebToken string
	Roles                    []authz.Role
	Superuser                string
	SharePermission          string
	ShareableRoles           []string
	Engine                   authz.Engine
	// Policy says Options.Policy decides every permission.
	Policy bool
	Audit  func(context.Context, kernel.Audit)
}

// AdminIO is the terminal of the admin command line. Secret reads a line without echo;
// Start starts the app's modules and returns what stops them.
type AdminIO struct {
	Out, Err io.Writer
	Secret   func(prompt string) (string, error)
	Start    func() (stop func(), err error)
}

// UseAuth sets the Auth web mode signs in with, in place of Options.Auth, closing the one it
// replaces and dropping the commands and rules that one registered. It panics once Run, RunWeb,
// Handler or RunCLI has started the App.
func (a *App) UseAuth(x Auth) {
	a.mu.Lock()
	sealed, old, names := a.authSealed, a.auth, a.authNames
	if !sealed && old != x {
		a.auth, a.authNames, a.authErr = nil, nil, nil
	}
	a.mu.Unlock()
	if sealed {
		panic("scorix: UseAuth after the App started; call it before Run, RunWeb, Handler or RunCLI")
	}
	if old == x {
		return
	}
	a.forgetAuthNames(names)
	if old != nil {
		old.Close()
	}
	if err := a.attachAuth(x); err != nil {
		a.failAuth(err)
	}
}

func (a *App) attachAuth(x Auth) error {
	if v := x.SeamVersion(); v != AuthSeamVersion {
		a.mu.Lock()
		a.auth = x
		a.mu.Unlock()
		return fmt.Errorf("scorix: the Auth %T was written for auth seam version %d, but this scorix speaks version %d; use the auth module released with this scorix", x, v, AuthSeamVersion)
	}
	a.mu.Lock()
	a.auth, a.attaching = x, &authNames{}
	a.mu.Unlock()
	err := x.Attach(a, a.authHost())
	a.mu.Lock()
	a.authNames, a.attaching = a.attaching, nil
	a.mu.Unlock()
	return err
}

type authNames struct{ commands, rules, types, events []string }

func (a *App) noteAuthName(list func(*authNames) *[]string, name string) {
	if a.attaching != nil {
		l := list(a.attaching)
		*l = append(*l, name)
	}
}

func (a *App) forgetAuthNames(n *authNames) {
	if n == nil {
		return
	}
	a.reg.Remove(n.commands...)
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, name := range n.rules {
		delete(a.rules, name)
	}
	for _, name := range n.types {
		delete(a.reqTypes, name)
	}
	for _, name := range n.events {
		delete(a.eventRules, name)
	}
}

func (a *App) sealAuth() {
	a.mu.Lock()
	a.authSealed = true
	a.mu.Unlock()
}

func (a *App) authHost() AuthHost {
	roles, super := a.declaredRoles()
	return AuthHost{
		Service: a.identityService(), Title: a.opts.Title, WebToken: a.opts.WebToken,
		Roles: roles, Superuser: super,
		SharePermission: a.opts.Authz.SharePermission, ShareableRoles: a.opts.Authz.ShareableRoles,
		Engine: a.opts.Authz.Engine, Policy: a.opts.Policy != nil, Audit: a.audit,
	}
}

func (a *App) identityService() string {
	if a.cfg.App.Identifier != "" {
		return a.cfg.App.Identifier
	}
	return a.cfg.App.Name
}

func (a *App) failAuth(err error) {
	a.mu.Lock()
	if a.authErr == nil {
		a.authErr = err
	}
	a.mu.Unlock()
}

func (a *App) authFailure() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.authErr
}

func (a *App) prepareAuth() error {
	a.sealAuth()
	a.authPrepared.Do(func() {
		if a.authFailure() != nil {
			return
		}
		if err := a.refuseUnreadWebEnv(os.Environ()); err != nil {
			a.failAuth(err)
			return
		}
		guarded, people, err := a.auth.Prepare()
		a.mu.Lock()
		a.guarded, a.people = guarded, people
		a.mu.Unlock()
		if err != nil {
			a.failAuth(err)
		}
	})
	return a.authFailure()
}

func (a *App) webCaller(r *http.Request) (ctx context.Context, fresh bool, err error) {
	if err := a.authFailure(); err != nil {
		return nil, false, err
	}
	ctx, fresh, err = a.auth.Caller(r.WithContext(kernel.WithVia(r.Context(), kernel.ViaWebSocket)))
	if err != nil {
		return nil, false, err
	}
	if _, named := kernel.PrincipalFrom(ctx); !named {
		return nil, false, errAuthNamedNoOne
	}
	return atdevice.Clear(ctx), fresh, nil
}

var errAuthNamedNoOne = errors.New("the app's Auth accepted the request without naming a principal")

func (a *App) refuseWebPage(w http.ResponseWriter, r *http.Request, err error) {
	if pages, ok := a.auth.(AuthPages); ok && a.authFailure() == nil && pages.Refuse(w, r, err) {
		return
	}
	refuseWeb(w, err)
}

func (a *App) mountAuth(mux *http.ServeMux) {
	if pages, ok := a.auth.(AuthPages); ok && a.authFailure() == nil {
		pages.Mount(mux)
	}
}

var errNoSessions = errors.New("the app's Auth reported a one-time credential but starts no session: it does not implement app.AuthSessions")

func (a *App) startSession(w http.ResponseWriter, r *http.Request, who context.Context) error {
	s, ok := a.auth.(AuthSessions)
	if !ok {
		return errNoSessions
	}
	return s.StartSession(w, r, who)
}

func (a *App) watchSession(r *http.Request, who context.Context, done <-chan struct{}, end func()) func() bool {
	if w, ok := a.auth.(AuthWatcher); ok {
		if p, named := kernel.PrincipalFrom(who); named {
			r = r.WithContext(kernel.WithPrincipal(r.Context(), p))
		}
		return w.Watch(r, done, end)
	}
	return func() bool { return true }
}

func (a *App) serveAuth(ctx context.Context, addr string) error {
	if s, ok := a.auth.(AuthServer); ok {
		return s.Serve(ctx, addr)
	}
	return nil
}

func (a *App) stepUpHint(ctx context.Context, err error) error {
	fe, ok := errors.AsType[*fault.Error](err)
	if !ok || fe.Code != fault.CodeStepUp || kernel.ViaFrom(ctx) != kernel.ViaWebSocket {
		return err
	}
	s, ok := a.auth.(AuthStepUp)
	if !ok {
		return err
	}
	if hinted := s.StepUp(ctx, fe); hinted != nil {
		return hinted
	}
	return err
}

func (a *App) runAdmin(words []string, cio cliIO) int {
	admin, ok := a.auth.(AuthAdmin)
	if !ok {
		_, _ = fmt.Fprintln(cio.err, "error: admin needs user accounts, which this app keeps none of; sign people in with github.com/tradalab/scorix/auth")
		return ExitUnavailable
	}
	ctx := caller(context.Background(), kernel.ViaCLI, LocalPrincipal())
	return admin.Admin(ctx, words, AdminIO{
		Out: cio.out, Err: cio.err,
		Secret: func(prompt string) (string, error) { return readSecret(cio, prompt) },
		Start: func() (func(), error) {
			if err := a.startModules(); err != nil {
				return nil, err
			}
			return a.stopModules, nil
		},
	})
}

func (a *App) closeAuth() {
	if az := a.Authz(); az != nil {
		az.Close()
	}
	a.auth.Close()
}

func refuseWeb(w http.ResponseWriter, err error) {
	if fault.CodeOf(err) == fault.CodeUnauthenticated || errors.Is(err, kernel.ErrNotMine) {
		http.Error(w, "unauthorized: "+err.Error(), http.StatusUnauthorized)
		return
	}
	if connect.CodeOf(err) == connect.CodeUnauthenticated {
		http.Error(w, "unauthorized: "+err.Error(), http.StatusUnauthorized)
		return
	}
	http.Error(w, "web sign-in is misconfigured or unavailable: "+err.Error(), http.StatusInternalServerError)
}

var coreWebEnv = []string{"SCORIX_WEB_INSECURE", "SCORIX_WEB_HOST", "SCORIX_WEB_PORT", "SCORIX_WEB_TOKEN", "SCORIX_WEB_HOSTS", "SCORIX_WEB_ORIGIN", "SCORIX_WEB_HSTS", "SCORIX_WEB_TRUSTED_PROXIES"}

func envNamed(name string, patterns []string) bool {
	return slices.ContainsFunc(patterns, func(p string) bool {
		if prefix, ok := strings.CutSuffix(p, "*"); ok {
			return strings.HasPrefix(name, prefix)
		}
		return p == name
	})
}

func (a *App) refuseUnreadWebEnv(environ []string) error {
	var declared []string
	if e, ok := a.auth.(AuthEnv); ok {
		declared = e.EnvNames()
	}
	var names []string
	for _, kv := range environ {
		name, v, _ := strings.Cut(kv, "=")
		if v != "" && strings.HasPrefix(name, "SCORIX_WEB_") && !envNamed(name, coreWebEnv) && !envNamed(name, declared) {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return nil
	}
	slices.Sort(names)
	if len(declared) == 0 {
		return fmt.Errorf("scorix web: %s signs people in, which this app does not: it has no app.Options.Auth; add github.com/tradalab/scorix/auth and set app.Options.Auth = auth.New(auth.Options{...}), or unset it", strings.Join(names, ", "))
	}
	return fmt.Errorf("scorix web: %s is read by neither scorix nor the app's Auth %T; check the name, or unset it", strings.Join(names, ", "), a.auth)
}
