package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/tradalab/scorix/app"
	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/auditlog"
	"github.com/tradalab/scorix/auth/identity/backend"
	"github.com/tradalab/scorix/auth/identity/events"
	"github.com/tradalab/scorix/auth/identity/memory"
	"github.com/tradalab/scorix/auth/internal/web"
	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/logger"
	"github.com/tradalab/scorix/pat"
	"github.com/tradalab/scorix/webtoken"
)

const socketRecheckEvery = 30 * time.Second

const sweepWebSessionsEvery = time.Hour

type webAuth struct {
	cfg        WebAuth
	sessions   *identity.Sessions
	open       backend.Opener
	prepared   sync.Once
	chain      kernel.Authenticator
	guarded    bool
	people     bool
	login      *web.Server
	stamps     *identity.UserStamps
	stopStamps func()
	bus        identity.Bus
	jobs       identity.JobClaimer
	closeBus   func()
	dir        identity.AccountStore
	release    func()
	clientIP   web.ClientIP
	claimRoles backend.RoleSource
	err        error

	stores      identity.Stores
	grants      authz.Writer
	expiring    authz.Sweeper
	engine      authz.Engine
	subject     authz.SubjectFunc
	pats        *identity.PATs
	auditLog    *auditlog.AuditLog
	retention   time.Duration
	life        lifecycleEnv
	hooks       *identity.Hooks
	events      *events.EventQueue
	durable     *events.Dispatcher
	stopDurable context.CancelFunc
	set         *setSink
	passkeys    *webPasskeys
	cookies     web.Cookies
	token       webToken
	socketPoll  time.Duration
}

type webToken struct{ secret string }

func (t webToken) authenticator() kernel.Authenticator {
	return webtoken.Token(t.secret, webtoken.LegacyCookie)
}

func (t webToken) inQuery(r *http.Request) bool {
	q := r.URL.Query().Get("token")
	return q != "" && t.secret != "" && webtoken.Equal(t.secret, q)
}

type webPasskeys struct {
	rpID    string
	origins []string
}

type webStamps struct{ users *identity.UserStamps }

func (s webStamps) Stamp(ctx context.Context, p kernel.Principal) (string, error) {
	if p == webtoken.Principal || s.users.Users == nil {
		return "", nil
	}
	return s.users.Stamp(ctx, p)
}

func (a *appAuth) web() *webAuth {
	a.once.Do(func() {
		w := &webAuth{sessions: identity.NewSessions(memory.NewSessions()), token: webToken{secret: a.host.WebToken}, socketPoll: socketRecheckEvery}
		fail := func(err error) {
			if err != nil && w.err == nil {
				w.err = err
			}
		}
		var err error
		w.cfg, err = a.webConfig()
		fail(err)
		w.retention = w.cfg.auditRetention()
		w.life = lifecycleOf(w.cfg)
		w.hooks, err = a.identityHooks(w)
		fail(err)
		w.cookies = a.webCookies(w.cfg)
		w.sessions.Idle, w.sessions.Absolute, w.sessions.MFAACR = w.cfg.SessionIdle, w.cfg.SessionAbsolute, w.cfg.mfaACR()
		w.sessions.MFAIdle, w.sessions.MFAAbsolute = w.cfg.MFASessionIdle, w.cfg.MFASessionAbsolute
		chain := []kernel.Authenticator{w.sessions.Authenticator(w.cookies.FromCall)}
		if w.cfg.Local {
			w.pats = &identity.PATs{}
			chain = append([]kernel.Authenticator{pat.Authenticator{Prefix: a.tokenPrefix(), Store: lazyPATs{w}}}, chain...)
		}
		chain = append(chain, w.cfg.Proxies...)
		if a.host.WebToken != "" {
			chain = append(chain, w.token.authenticator())
		}
		w.chain = kernel.Chain(chain...)
		w.clientIP = web.ClientIP{Proxies: w.cfg.ClientIPProxies}
		fail(a.checkTokenPrefix())
		fail(a.checkClaimRoles(w.cfg))
		w.claimRoles = w.cfg.roleSource()
		w.login, err = a.signInPages(w)
		fail(err)
		w.people = len(w.cfg.Proxies) > 0 || w.login != nil
		w.guarded = a.host.WebToken != "" || w.people
		a.w = w
	})
	return a.w
}

func (a *appAuth) signInPages(w *webAuth) (*web.Server, error) {
	providers := w.cfg.webProviders()
	pg := a.opts.Pages
	o := a.accountOptions(w.cfg)
	o.Go, o.Sessions, o.Providers, o.ClientIP, o.Strings = a.bg.detach, w.sessions, providers, w.clientIP, a.opts.Strings
	o.Prefix, o.Locales, o.Mail = pg.Prefix, pg.Locales, a.opts.Mail
	o.Brand = web.Brand{Title: pg.Title, LogoURL: pg.LogoURL, CSS: pg.CSS, Template: pg.Template}
	o.Hooks, o.Changed, o.MFAIssuer, o.MFAACR = w.hooks, a.forgetDecisions, a.host.Title, w.cfg.MFAACR
	o.Breaches, o.Local, o.Cookies = w.life.breaches, w.cfg.Local, w.cookies
	o.MFARequired, _ = mfaRoles(w.cfg.MFARequired)
	if w.claimRoles != nil {
		o.SignedIn = a.recordClaimRoles
	}
	if file := w.cfg.Htpasswd; file != "" {
		var err error
		if o.Htpasswd, err = web.NewBasic(file); err != nil {
			return nil, err
		}
	}
	if w.cfg.LocalAdminOnly {
		super := a.firstAdminRole()
		o.LocalAllowed = func(u identity.User) bool {
			held, err := w.login.Accounts().Holds(context.Background(), u, super)
			return err == nil && held
		}
	}
	if w.cfg.Local {
		w.stamps = &identity.UserStamps{TTL: a.lifetimes().Stamp}
		w.sessions.Stamps = webStamps{w.stamps}
		o.Forget = w.stamps.Forget
	}
	if err := a.publicOrigins(w, &o, providers); err != nil {
		return nil, err
	}
	if !o.Local && o.Htpasswd == nil && len(providers) == 0 {
		return nil, nil
	}
	return web.New(o)
}

func (a *appAuth) pagePath(p string) string {
	if a.opts.Pages.Prefix != "" {
		return a.opts.Pages.Prefix + p
	}
	return web.DefaultPrefix + p
}

func originOf(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") || (u.Path != "" && u.Path != "/") || u.RawQuery != "" {
		return "", fmt.Errorf("%q is not scheme://host[:port]", raw)
	}
	return u.Scheme + "://" + u.Host, nil
}

func (a *appAuth) publicOrigins(w *webAuth, o *web.Options, providers []web.Provider) error {
	public, _ := originOf(w.cfg.Origin)
	var fromIdP []string
	for _, p := range providers {
		if origin, err := originOf(strings.TrimSuffix(p.RedirectURL, a.pagePath("/callback"))); p.RedirectURL != "" && err == nil {
			fromIdP = append(fromIdP, origin)
		}
	}
	if a.opts.Mailer != nil && w.cfg.Local {
		o.Mailer, o.Origin = a.opts.Mailer, public
		if o.Origin == "" && len(fromIdP) > 0 {
			o.Origin = fromIdP[0]
		}
		if o.Origin == "" {
			return errors.New("scorix web: auth.Options.Mailer sends sign-in links, which need SCORIX_WEB_ORIGIN, the public origin such as https://app.example.com")
		}
	}
	if !w.cfg.Passkeys {
		return nil
	}
	pk := &webPasskeys{rpID: w.cfg.PasskeyRPID}
	for _, v := range w.cfg.PasskeyOrigins {
		origin, err := originOf(v)
		if err != nil {
			return fmt.Errorf("scorix web: SCORIX_WEB_PASSKEY_ORIGINS: %w", err)
		}
		pk.origins = append(pk.origins, origin)
	}
	switch {
	case len(pk.origins) > 0:
	case public != "":
		pk.origins = []string{public}
	default:
		pk.origins = fromIdP
	}
	if len(pk.origins) == 0 {
		return errors.New("scorix web: SCORIX_WEB_PASSKEYS=1 needs a stable public origin; set SCORIX_WEB_ORIGIN or SCORIX_WEB_PASSKEY_ORIGINS")
	}
	w.passkeys = pk
	return nil
}

func (a *appAuth) webCookies(c WebAuth) web.Cookies {
	if c.CookieName != "" {
		return web.NewCookies(c.CookieName)
	}
	return web.NewCookies(web.CookieStem(a.host.Service))
}

var errNoIdentity = errors.New("set auth.Options.Store, such as provider.New(db.SQL, \"sqlite\") from github.com/tradalab/scorix/auth/identity/sqlstore/provider")

func (a *appAuth) prepareWebSessions() {
	w := a.web()
	w.prepared.Do(func() {
		if w.err != nil {
			return
		}
		w.open = a.opts.Store
		switch {
		case w.open != nil:
		case w.cfg.Local:
			w.err = fmt.Errorf("scorix web: SCORIX_WEB_LOCAL=1 keeps users in a database; %w", errNoIdentity)
		case w.cfg.Sessions == "sql":
			w.err = fmt.Errorf("scorix web: SCORIX_WEB_SESSIONS=sql keeps sessions in a database; %w", errNoIdentity)
		}
	})
}

func (a *appAuth) openWebSessions(ctx context.Context) {
	w := a.web()
	if w.err != nil {
		return
	}
	if open := w.open; open != nil {
		w.open = nil
		b, err := open(ctx, backend.OpenOptions{Service: a.host.Service, Serve: true})
		if err != nil {
			w.err = fmt.Errorf("scorix web: auth.Options.Store: %w", err)
			return
		}
		w.release = b.Release
		if err := sharedReady(b); err != nil {
			w.err = fmt.Errorf("scorix web: auth.Options.Store: %w", err)
			return
		}
		w.jobs = b.Jobs
		a.openBus(w, b.Bus)
		switch {
		case w.cfg.Sessions == "memory":
		case b.Sessions != nil:
			w.sessions.Store = b.Sessions
		case w.cfg.Sessions == "sql":
			w.err = errors.New("scorix web: SCORIX_WEB_SESSIONS=sql, but auth.Options.Store keeps no sessions")
			return
		}
		if w.cfg.Local {
			if err := a.openIdentity(w, b); err != nil {
				w.err = fmt.Errorf("scorix web: SCORIX_WEB_LOCAL: %w", err)
				return
			}
		}
	}
}

func (a *appAuth) openIdentity(w *webAuth, b backend.Backend) error {
	dir := b.Accounts
	if dir == nil {
		return errors.New("auth.Options.Store keeps no user accounts")
	}
	w.dir = dir
	w.stamps.Users, w.stamps.IdPMaxAge, w.stamps.Bus = dir, w.life.idpMaxAge, w.bus
	w.stopStamps = w.stamps.Listen()
	w.login.Attach(dir)
	st := b.Stores
	if st.Notices != nil {
		st.Notices = pushedNotices{NoticeStore: st.Notices, push: a.pushNotice}
	}
	w.stores = st
	if st.Audit != nil {
		w.auditLog = auditlog.SQLAuditor(st.Audit, w.retention)
		w.auditLog.Users, w.auditLog.Target, w.auditLog.Sink = dir, a.auditTarget, w.cfg.AuditSink
	}
	w.pats.Tokens, w.pats.Users, w.pats.IdPMaxAge = st.Tokens, dir, w.life.idpMaxAge
	engine := a.host.Engine
	if engine == nil && b.Authz != nil && !a.host.Policy {
		roles, _ := a.declaredRoles()
		var err error
		if w.engine, w.subject, err = b.Authz(roles, w.claimRoles); err != nil {
			return err
		}
		engine = w.engine
	}
	if engine != nil {
		w.grants, _ = engine.(authz.Writer)
		w.expiring, _ = engine.(authz.Sweeper)
	}
	w.login.AttachStores(w.stores, grantsInUnit(w, engine))
	if w.durable != nil && st.Outbox != nil {
		if w.set != nil {
			w.set.outbox.Store(true)
		}
		w.durable.Use(st.Outbox)
		run, stop := context.WithCancel(context.Background())
		w.stopDurable = stop
		go w.durable.Run(run)
	}
	if w.passkeys != nil {
		if b.Passkeys == nil {
			return errors.New("SCORIX_WEB_PASSKEYS=1, but auth.Options.Store checks no passkeys")
		}
		name := a.host.Title
		if name == "" {
			name = "scorix"
		}
		rp, err := b.Passkeys(w.passkeys.rpID, name, w.passkeys.origins)
		if err != nil {
			return fmt.Errorf("SCORIX_WEB_PASSKEYS: %w", err)
		}
		w.login.AttachPasskeys(rp)
	}
	return nil
}

type lazyPATs struct{ w *webAuth }

func (l lazyPATs) Lookup(ctx context.Context, hash [32]byte) (pat.Grant, error) {
	if l.w.pats.Tokens == nil {
		return pat.Grant{}, pat.ErrUnknown
	}
	return l.w.pats.Lookup(ctx, hash)
}

func (l lazyPATs) Used(ctx context.Context, hash [32]byte, at time.Time) {
	if l.w.pats.Tokens != nil {
		l.w.pats.Used(ctx, hash, at)
	}
}

func (a *appAuth) releaseWebUsers() {
	w := a.w
	if w == nil {
		return
	}
	if w.release != nil {
		w.release()
		w.release = nil
	}
	if w.stopStamps != nil {
		w.stopStamps()
		w.stopStamps = nil
	}
	if w.closeBus != nil {
		w.closeBus()
		w.closeBus, w.bus = nil, nil
	}
	if w.events != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := w.events.Close(ctx); err != nil {
			logger.Warn("scorix web: identity events were still being delivered at shutdown", "error", err, "dropped", w.events.Dropped())
		}
	}
	if w.stopDurable != nil {
		w.stopDurable()
		w.stopDurable = nil
	}
	if w.durable != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := w.durable.Close(ctx); err != nil {
			logger.Warn("scorix web: durable identity events were still being delivered at shutdown", "error", err)
		}
	}
}

func (a *appAuth) announceFirstAdmin(addr string) {
	w := a.web()
	if w.dir == nil || w.err != nil {
		return
	}
	if w.cfg.AdminReset {
		start := time.Now()
		u, created, err := w.login.ResetAdmin(context.Background(), w.cfg.FirstAdminLogin, w.cfg.FirstAdminPasswordFile)
		a.recordAdmin(context.Background(), backend.Backend{}, "reset", adminTarget{Login: w.cfg.FirstAdminLogin, UserID: u.ID}, time.Since(start), err)
		if err != nil {
			w.err = fmt.Errorf("scorix web: SCORIX_WEB_ADMIN_RESET: %w", err)
			return
		}
		logger.Warn("scorix: SCORIX_WEB_ADMIN_RESET=1 reset the break-glass administrator; unset it now", "login", w.cfg.FirstAdminLogin, "created", created)
	}
	link, err := w.login.FirstAdmin(context.Background(), w.cfg.FirstAdminLogin, w.cfg.FirstAdminPasswordFile)
	if err != nil {
		w.err = fmt.Errorf("scorix web: the first admin: %w", err)
		return
	}
	if link == "" {
		return
	}
	logger.Warn("scorix: create the first admin at " + setupOrigin(addr, w.cfg.Origin) + link)
}

func setupOrigin(addr, public string) string {
	if origin, err := originOf(public); public != "" && err == nil {
		return origin
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		host, port = addr, ""
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "localhost"
	}
	if port == "" {
		return "http://" + host
	}
	return "http://" + net.JoinHostPort(host, port)
}

func (a *appAuth) sweepWebSessions(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a.runOnOneReplica(ctx, "session-sweep", every, func() {
				if _, err := a.web().sessions.Sweep(ctx); err != nil && ctx.Err() == nil {
					logger.Warn("scorix web: sweeping ended sessions failed", "error", err)
				}
			})
		}
	}
}

func (a *appAuth) startWebSession(w http.ResponseWriter, r *http.Request, ctx context.Context) error {
	p, _ := kernel.PrincipalFrom(ctx)
	info, _ := kernel.AuthInfoFrom(ctx)
	secret, err := a.web().sessions.Start(r.Context(), identity.Session{Principal: p, Info: info})
	if err != nil {
		return err
	}
	a.web().cookies.Set(w, r, secret)
	return nil
}

func (a *appAuth) watchWebSession(r *http.Request, done <-chan struct{}, end func()) func() bool {
	secret := a.web().cookies.Of(r)
	if secret == "" || a.bearsToken(r) {
		return a.watchCredential(r, done, end)
	}
	sessions := a.web().sessions
	ctx := r.Context()
	sess, err := sessions.Get(ctx, secret)
	if errors.Is(err, identity.ErrNoSession) {
		return a.watchCredential(r, done, end)
	}
	check := &socketCheck{now: func() time.Time { return sessionClock(sessions) }, get: func(ctx context.Context) error {
		_, err := sessions.Get(ctx, secret)
		return err
	}}
	check.good = check.now()
	check.checked = check.good
	if !check.record(err, check.good) {
		return func() bool { return false }
	}
	ended, stop := sessions.Watch(identity.IDOf(secret))
	go func() {
		defer stop()
		var expires <-chan time.Time
		if !sess.Expires.IsZero() {
			timer := time.NewTimer(time.Until(sess.Expires))
			defer timer.Stop()
			expires = timer.C
		}
		select {
		case <-done:
			return
		case <-ended:
		case <-expires:
		}
		end()
	}()
	return func() bool { return check.touch(ctx) }
}

func (a *appAuth) bearsToken(r *http.Request) bool {
	raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return ok && a.web().pats != nil && strings.HasPrefix(raw, a.tokenPrefix()+"_")
}

var errSocketCallerChanged = fault.New(fault.CodeUnauthenticated, "the credential behind this socket now names another caller")

func (a *appAuth) watchCredential(r *http.Request, done <-chan struct{}, end func()) func() bool {
	w := a.web()
	if !w.guarded {
		return func() bool { return true }
	}
	ctx := r.Context()
	call := kernel.Call{Header: r.Header, Peer: r.RemoteAddr, Secure: web.Secure(r)}
	opened, named := kernel.PrincipalFrom(ctx)
	check := &socketCheck{now: func() time.Time { return sessionClock(w.sessions) }, get: func(ctx context.Context) error {
		authed, err := w.chain.Authenticate(ctx, call)
		if err != nil {
			if w.token.inQuery(r) {
				return nil
			}
			return err
		}
		p, _ := kernel.PrincipalFrom(authed)
		if !named {
			opened, named = p, true
		}
		if opened != p {
			return errSocketCallerChanged
		}
		return nil
	}}
	check.good = check.now()
	if !check.poll(ctx) {
		return func() bool { return false }
	}
	go func() {
		t := time.NewTicker(w.socketPoll)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				if !check.poll(ctx) {
					end()
					return
				}
			}
		}
	}()
	return func() bool { return check.touch(ctx) }
}

const (
	socketCheckFailures = 3
	socketCheckGrace    = 2 * time.Minute
)

type socketCheck struct {
	mu            sync.Mutex
	now           func() time.Time
	get           func(context.Context) error
	checked, good time.Time
	failures      int
}

func (c *socketCheck) touch(ctx context.Context) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if c.failures == 0 && now.Sub(c.checked) < socketRecheckEvery {
		return true
	}
	return c.record(c.get(ctx), now)
}

func (c *socketCheck) poll(ctx context.Context) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	return c.record(c.get(ctx), now)
}

func (c *socketCheck) record(err error, now time.Time) bool {
	c.checked = now
	switch {
	case err == nil:
		c.failures, c.good = 0, now
		return true
	case errors.Is(err, identity.ErrNoSession), fault.CodeOf(err) == fault.CodeUnauthenticated:
		return false
	}
	c.failures++
	logger.Warn("scorix web: the credential behind a socket could not be checked", "error", err, "failures", c.failures)
	return c.failures < socketCheckFailures && now.Sub(c.good) < socketCheckGrace
}

func sessionClock(s *identity.Sessions) time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

type webSession struct {
	Handle    string    `json:"handle"`
	Created   time.Time `json:"created"`
	Seen      time.Time `json:"seen"`
	Expires   time.Time `json:"expires"`
	IP        string    `json:"ip"`
	UserAgent string    `json:"userAgent"`
	Current   bool      `json:"current"`
}

func (a *appAuth) registerSessionCommands() {
	current := func(ctx context.Context) (kernel.Principal, string, error) {
		p, ok := kernel.PrincipalFrom(ctx)
		info, _ := kernel.AuthInfoFrom(ctx)
		if !ok || info.Session == "" {
			return p, "", fault.New(fault.CodeInvalid, "this caller did not sign in with a web session")
		}
		return p, info.Session, nil
	}
	a.Command("sys:auth:logout", func(ctx context.Context, _ json.RawMessage, _ app.ChunkStream) (any, error) {
		p, h, err := current(ctx)
		if err != nil {
			return nil, err
		}
		_, err = a.web().sessions.End(ctx, p, h)
		if err == nil {
			a.emitEvent(ctx, identity.EventSessionRevoked, p, map[string]any{"session": h, "reason": "logout"})
		}
		return nil, err
	})
	a.Rule("sys:auth:logout", kernel.Rule{Effect: kernel.EffectIdempotent})
	a.declareTarget("sys:auth:logout")
	a.Command("sys:auth:sessions", func(ctx context.Context, _ json.RawMessage, _ app.ChunkStream) (any, error) {
		p, h, err := current(ctx)
		if err != nil {
			return nil, err
		}
		live, err := a.web().sessions.Of(ctx, p)
		if err != nil {
			return nil, err
		}
		out := []webSession{}
		for _, s := range live {
			out = append(out, webSession{Handle: s.Handle(), Created: s.Created, Seen: s.Seen, Expires: s.Expires, IP: s.IP, UserAgent: s.UserAgent, Current: s.Handle() == h})
		}
		return out, nil
	})
	a.Rule("sys:auth:sessions", kernel.Rule{Effect: kernel.EffectReadonly})
	a.Command("sys:auth:revoke", func(ctx context.Context, data json.RawMessage, _ app.ChunkStream) (any, error) {
		p, _, err := current(ctx)
		if err != nil {
			return nil, err
		}
		var req struct {
			Handle string `json:"handle"`
		}
		if err := json.Unmarshal(data, &req); err != nil || req.Handle == "" {
			return nil, fault.New(fault.CodeInvalid, `sys:auth:revoke takes {"handle": "<a handle from sys:auth:sessions>"}`)
		}
		ended, err := a.web().sessions.End(ctx, p, req.Handle)
		if err != nil {
			return nil, err
		}
		if !ended {
			return nil, fault.Errorf(fault.CodeNotFound, "no session %s of yours is live", req.Handle)
		}
		a.emitEvent(ctx, identity.EventSessionRevoked, p, map[string]any{"session": req.Handle, "reason": "revoked"})
		return nil, nil
	})
	a.Rule("sys:auth:revoke", kernel.Rule{Effect: kernel.EffectIdempotent, Audit: true, MaxAge: a.lifetimes().SessionRevokeMaxAge})
	a.declareTarget("sys:auth:revoke")
}
