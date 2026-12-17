package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"

	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/internal/ipc"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/logger"
)

// Authz turns on permission checks for every rule that names a permission. Roles and
// Superuser are what codegen emits as handler.Roles and handler.Superuser; with no Roles the
// built-in roles apply: DefaultAdminRole, the superuser, and OperatorRole.
type Authz struct {
	// Engine decides, such as authz.NewClaimEngine over an IdP's role claim; nil is the engine the
	// app's Auth returns, such as the grants of SCORIX_WEB_LOCAL=1. Not with Policy or AllowAll.
	Engine    authz.Engine
	Roles     []authz.Role
	Superuser string
	// SharePermission, when set, lets a holder of it on one resource list, grant and revoke
	// that resource's grants of ShareableRoles without scorix.roles.grant.
	SharePermission string
	ShareableRoles  []string
	// AllowAll lets web mode run with many signed-in people and nothing deciding permissions,
	// so every one of them holds every permission; SCORIX_AUTHZ_MODE=allow-all does the same.
	AllowAll bool
	// UnsafeMode lets web mode start with SCORIX_AUTHZ_MODE disabled or permissive while people
	// sign in, as SCORIX_AUTHZ_MODE_UNSAFE=1 does; without either it refuses to start.
	UnsafeMode bool
	// Enrich, when set, may add properties to each authorization subject; its error fails it.
	Enrich func(ctx context.Context, e *authz.Entity) error
}

// The permissions scorix's own sys:auth:* commands name. PermUsersManage creates, changes and
// removes users, their invites and tokens; PermRolesGrant binds roles, keeps teams and grants;
// PermSessionsRevoke lists and ends other people's sessions.
const (
	PermUsersManage    = "scorix.users.manage"
	PermRolesGrant     = "scorix.roles.grant"
	PermSessionsRevoke = "scorix.sessions.revoke"
	PermAuditRead      = "scorix.audit.read"
	PermTokensOwn      = "scorix.tokens.own"
	PermDirectoryRead  = "scorix.directory.read"
)

// DefaultAdminRole is the superuser role an app that declares no roles gets, a fresh copy
// each call. It holds every scorix.* permission.
func DefaultAdminRole() authz.Role {
	return authz.Role{
		Name:        "admin",
		Permissions: []string{PermUsersManage, PermRolesGrant, PermSessionsRevoke, PermAuditRead, PermTokensOwn, PermDirectoryRead},
		Description: "manages users, teams, roles, grants, sessions and tokens, and reads the audit log and the directory",
	}
}

// OperatorRole is the built-in role that runs accounts but gives no roles: it lacks
// scorix.roles.grant and is not superuser, so it changes no account holding more than it does.
func OperatorRole() authz.Role {
	return authz.Role{
		Name:        "operator",
		Permissions: []string{PermUsersManage, PermSessionsRevoke, PermAuditRead, PermTokensOwn, PermDirectoryRead},
		Description: "manages users, their sessions and tokens, and reads the audit log and the directory, but grants no role",
	}
}

func (a *App) declaredRoles() ([]authz.Role, string) {
	if len(a.opts.Authz.Roles) == 0 {
		admin := DefaultAdminRole()
		return []authz.Role{admin, OperatorRole()}, admin.Name
	}
	return a.opts.Authz.Roles, a.opts.Authz.Superuser
}

const modeAllowAll = "allow-all"

func authzMode() (mode authz.Mode, allowAll bool, err error) {
	v := strings.TrimSpace(os.Getenv("SCORIX_AUTHZ_MODE"))
	if v == modeAllowAll {
		return authz.Disabled, true, nil
	}
	if mode, err = authz.ParseMode(v); err != nil {
		return "", false, fmt.Errorf("scorix: SCORIX_AUTHZ_MODE is %q; set enforcing, permissive, disabled or allow-all", v)
	}
	return mode, false, nil
}

func (a *App) newAuthorizer(e authz.Engine, parts AuthzParts) (*authz.Authorizer, error) {
	mode, _, err := authzMode()
	if err != nil {
		return nil, err
	}
	roles, super := a.declaredRoles()
	o := authz.Options{Mode: mode, Superuser: super, Roles: roles, RequireDeclared: true, Subject: parts.Subject, Auditor: a.authzAudit,
		Allowed: parts.Allowed, Bus: parts.Bus, Enrich: a.opts.Authz.Enrich, CacheTTL: a.lifetimes().AuthzCache}
	return authz.New(e, o), nil
}

func scorixOwn(name string) bool {
	for _, p := range []string{"sys:", "win:", "mod:"} {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

func appOwn(all map[string]kernel.Rule) map[string]kernel.Rule {
	out := map[string]kernel.Rule{}
	for name, r := range all {
		if !scorixOwn(name) {
			out[name] = r
		}
	}
	return out
}

func (a *App) validateRules(az *authz.Authorizer) error {
	a.mu.Lock()
	rules, events := appOwn(a.rules), appOwn(a.eventRules)
	a.mu.Unlock()
	if err := errors.Join(az.Validate(rules, events), a.validateSharing()); err != nil {
		return fmt.Errorf("scorix: authz refuses to start: %w", err)
	}
	return nil
}

func (a *App) validateSharing() error {
	z := a.opts.Authz
	if z.SharePermission == "" {
		if len(z.ShareableRoles) > 0 {
			return errors.New("app.Authz.ShareableRoles needs Authz.SharePermission to say who may share")
		}
		return nil
	}
	if len(z.ShareableRoles) == 0 {
		return errors.New("app.Authz.SharePermission needs Authz.ShareableRoles to say which roles a sharer grants")
	}
	roles, super := a.declaredRoles()
	held := super != ""
	var errs []error
	for _, r := range roles {
		held = held || slices.Contains(r.Permissions, z.SharePermission)
	}
	if !held {
		errs = append(errs, fmt.Errorf("app.Authz.SharePermission %s is granted by no declared role", z.SharePermission))
	}
	for _, name := range z.ShareableRoles {
		switch {
		case name == super:
			errs = append(errs, fmt.Errorf("app.Authz.ShareableRoles names the superuser role %q, which no sharer may grant", name))
		case !slices.ContainsFunc(roles, func(r authz.Role) bool { return r.Name == name }):
			errs = append(errs, fmt.Errorf("app.Authz.ShareableRoles names %q, which is not a declared role", name))
		}
	}
	return errors.Join(errs...)
}

func (a *App) startAuthz(ctx context.Context, web bool) error {
	a.sealAuth()
	if web {
		if err := a.prepareAuth(); err != nil {
			return err
		}
	}
	a.authzOnce.Do(func() {
		if err := a.openAuthz(ctx, web); err != nil {
			a.failAuth(err)
		}
	})
	return a.authFailure()
}

func (a *App) openAuthz(ctx context.Context, web bool) error {
	if err := a.authFailure(); err != nil {
		return err
	}
	mode, allowAll, err := authzMode()
	if err != nil {
		return err
	}
	parts, err := a.auth.Open(ctx, web)
	if err != nil {
		return err
	}
	if err := a.refuseConflicts(parts, allowAll, web); err != nil {
		return err
	}
	engine := a.opts.Authz.Engine
	if engine == nil {
		engine = parts.Engine
	}
	if engine != nil {
		az, err := a.newAuthorizer(engine, parts)
		if err != nil {
			return err
		}
		a.authorizer.Store(az)
		if err := a.validateRules(az); err != nil {
			return err
		}
	}
	if web {
		if err := a.requirePolicy(allowAll); err != nil {
			return err
		}
		if err := a.refuseUnsafeMode(mode, allowAll); err != nil {
			return err
		}
	}
	if mode != authz.Enforcing {
		logger.Warn("scorix authz: SCORIX_AUTHZ_MODE is not enforcing - denied calls are let through", "mode", os.Getenv("SCORIX_AUTHZ_MODE"))
	}
	return nil
}

func (a *App) refuseUnsafeMode(mode authz.Mode, allowAll bool) error {
	a.mu.Lock()
	people := a.people
	a.mu.Unlock()
	if mode == authz.Enforcing || allowAll || !people || a.Authz() == nil {
		return nil
	}
	if a.opts.Authz.UnsafeMode || os.Getenv("SCORIX_AUTHZ_MODE_UNSAFE") == "1" {
		logger.Warn("scorix authz: SCORIX_AUTHZ_MODE lets denied calls through while people sign in, on purpose", "mode", mode)
		return nil
	}
	return fmt.Errorf("scorix authz: SCORIX_AUTHZ_MODE=%s lets every signed-in person past every denied permission; set enforcing, or SCORIX_AUTHZ_MODE_UNSAFE=1 (app.Options.Authz.UnsafeMode) to run it on purpose", mode)
}

func (a *App) refuseConflicts(parts AuthzParts, allowAllMode, web bool) error {
	engine := a.opts.Authz.Engine != nil || parts.Engine != nil
	allow := allowAllMode || a.opts.Authz.AllowAll
	var errs []error
	if a.opts.Policy != nil {
		if parts.Claims {
			errs = append(errs, errors.New("app.Options.Policy decides every permission, so SCORIX_WEB_ROLES would never count; drop one"))
		}
		if allow {
			errs = append(errs, errors.New("app.Options.Policy decides every permission, so allow-all would never count; drop one"))
		}
		if a.opts.Authz.Engine != nil {
			errs = append(errs, errors.New("app.Options.Policy decides every permission, so app.Options.Authz.Engine would never count; drop one"))
		}
		if parts.Engine != nil {
			errs = append(errs, errors.New("app.Options.Policy decides every permission, so the engine the app's Auth keeps, such as the grants of SCORIX_WEB_LOCAL=1, would never count; drop one"))
		}
	}
	if a.opts.Authz.Engine != nil && parts.Engine != nil {
		errs = append(errs, errors.New("app.Options.Authz.Engine decides every permission, so the engine the app's Auth returned would never count; the Auth must build none when app.AuthHost.Engine is set"))
	}
	if web && parts.Allowed != nil && (a.opts.Policy != nil || !engine) {
		errs = append(errs, errors.New("the app's Auth checks each allowed decision, such as SCORIX_WEB_MFA_REQUIRED does, but no authorization engine decides, so that check would never run; set an engine or drop the check"))
	}
	if allow && (engine || parts.Claims) {
		errs = append(errs, errors.New("allow-all (app.Options.Authz.AllowAll or SCORIX_AUTHZ_MODE=allow-all) gives everyone every permission, but an authorization engine or SCORIX_WEB_ROLES also decides; drop one"))
	}
	if len(errs) > 0 {
		return fmt.Errorf("scorix authz: conflicting sources of permissions: %w", errors.Join(errs...))
	}
	return nil
}

func (a *App) declaresAccess() bool {
	if len(a.opts.Authz.Roles) > 0 || a.opts.Authz.SharePermission != "" {
		return true
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, rules := range []map[string]kernel.Rule{appOwn(a.rules), appOwn(a.eventRules)} {
		for _, r := range rules {
			if r.Permission != "" {
				return true
			}
		}
	}
	return false
}

var errNoPolicy = errors.New("scorix authz: web mode signs in more than one person and nothing decides permissions, so every signed-in user would hold every permission; " +
	"set SCORIX_WEB_LOCAL=1 (with github.com/tradalab/scorix/auth), app.Options.Authz.Engine, SCORIX_WEB_ROLES or app.Options.Policy, " +
	"or allow everyone everything on purpose with app.Options.Authz.AllowAll or SCORIX_AUTHZ_MODE=allow-all")

func (a *App) requirePolicy(allowAll bool) error {
	a.mu.Lock()
	people := a.people
	a.mu.Unlock()
	if a.opts.Policy != nil || a.Authz() != nil || !people || !a.declaresAccess() {
		return nil
	}
	if !allowAll && !a.opts.Authz.AllowAll {
		return errNoPolicy
	}
	logger.Warn("scorix authz: allow-all - every signed-in user holds every permission this app declares")
	return nil
}

func (a *App) policy() kernel.Policy {
	if a.opts.Policy != nil {
		return a.opts.Policy
	}
	if az := a.Authz(); az != nil {
		return appPolicy{az: az}
	}
	return allowAll
}

type appPolicy struct{ az *authz.Authorizer }

func atThisDevice(ctx context.Context, p kernel.Principal) bool {
	q, _ := kernel.PrincipalFrom(ctx)
	return kernel.AtDevice(ctx) && q == p
}

var (
	_ kernel.ResourcePolicy      = appPolicy{}
	_ kernel.ResourcePlanner     = appPolicy{}
	_ kernel.ResourceBatchPolicy = appPolicy{}
)

func (ap appPolicy) Allow(ctx context.Context, p kernel.Principal, permission string) error {
	if atThisDevice(ctx, p) {
		return nil
	}
	return ap.az.Allow(ctx, p, permission)
}

func (ap appPolicy) AllowOn(ctx context.Context, p kernel.Principal, permission string, r kernel.Resource) error {
	if atThisDevice(ctx, p) {
		return nil
	}
	return ap.az.AllowOn(ctx, p, permission, r)
}

func (ap appPolicy) AllowMany(ctx context.Context, p kernel.Principal, permission string, rs []kernel.Resource) ([]bool, error) {
	if atThisDevice(ctx, p) {
		all := make([]bool, len(rs))
		for i := range all {
			all[i] = true
		}
		return all, nil
	}
	return ap.az.AllowMany(ctx, p, permission, rs)
}

func (ap appPolicy) PlanFor(ctx context.Context, p kernel.Principal, permission, typ string) (kernel.Filter, error) {
	if atThisDevice(ctx, p) {
		return kernel.Filter{Kind: kernel.FilterAlways}, nil
	}
	return ap.az.PlanFor(ctx, p, permission, typ)
}

// Authz is the Authorizer that decides this app's calls, nil before the app starts or when it
// runs without authz. Its Hierarchy and Writer link resources and grant roles on any engine.
func (a *App) Authz() *authz.Authorizer {
	return a.authorizer.Load()
}

func (a *App) declaredPermissions() []string {
	set := map[string]bool{}
	roles, _ := a.declaredRoles()
	for _, r := range roles {
		for _, p := range r.Permissions {
			set[p] = true
		}
	}
	if sp := a.opts.Authz.SharePermission; sp != "" {
		set[sp] = true
	}
	a.mu.Lock()
	for _, rules := range []map[string]kernel.Rule{a.rules, a.eventRules} {
		for _, r := range rules {
			if r.Permission != "" {
				set[r.Permission] = true
			}
		}
	}
	a.mu.Unlock()
	out := make([]string, 0, len(set))
	for p := range set {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func (a *App) globalPermissions(ctx context.Context, p kernel.Principal) ([]string, bool) {
	declared := a.declaredPermissions()
	if atThisDevice(ctx, p) {
		return declared, true
	}
	if a.opts.Policy != nil {
		return []string{}, false
	}
	held, known := declared, true
	if az := a.Authz(); az != nil {
		held, known = az.Permissions(ctx, p, declared)
	}
	held = slices.DeleteFunc(held, func(perm string) bool { return !kernel.WithinAbilities(ctx, perm) })
	return held, known
}

// Superuser reports whether the caller holds the superuser role under the policy deciding this
// app's calls: an unnamed in-process call and the person at this device do, a credential with
// limited abilities and any caller under Options.Policy do not. The error may be a step-up.
func (a *App) Superuser(ctx context.Context) (bool, error) {
	p, named := kernel.PrincipalFrom(ctx)
	switch {
	case !named || atThisDevice(ctx, p):
		return true, nil
	case !kernel.WithinAbilities(ctx, "*"):
		return false, nil
	}
	ap, ok := a.policy().(appPolicy)
	if !ok {
		return false, nil
	}
	return ap.az.Superuser(ctx, p)
}

type postFilterKey struct{}

func withPostFilter(ctx context.Context, f func(res any) error) context.Context {
	return context.WithValue(ctx, postFilterKey{}, f)
}

func postFiltered(ctx context.Context, res any, err error) (any, error) {
	if err != nil || res == nil {
		return res, err
	}
	if f, ok := ctx.Value(postFilterKey{}).(func(any) error); ok {
		if err := f(res); err != nil {
			return nil, err
		}
	}
	return res, nil
}

func filteredCommand(fn ipc.CmdFunc) ipc.CmdFunc {
	return func(ctx context.Context, data json.RawMessage, s ipc.Stream) (any, error) {
		if _, ok := ctx.Value(postFilterKey{}).(func(any) error); ok && s != nil {
			s = filteredChunks{Stream: s, ctx: ctx}
		}
		res, err := fn(ctx, data, s)
		return postFiltered(ctx, res, err)
	}
}

type filteredChunks struct {
	ipc.Stream
	ctx context.Context
}

func (f filteredChunks) Chunk(v any) error {
	v, err := postFiltered(f.ctx, v, nil)
	if err != nil {
		return err
	}
	return f.Stream.Chunk(v)
}

type filteredStream struct {
	ipc.RawStream
	ctx context.Context
}

func (f filteredStream) Send(v any) error {
	v, err := postFiltered(f.ctx, v, nil)
	if err != nil {
		return err
	}
	return f.RawStream.Send(v)
}

func filteredRPC(fn ipc.Handler) ipc.Handler {
	return func(ctx context.Context, raw ipc.RawStream) error {
		if _, ok := ctx.Value(postFilterKey{}).(func(any) error); ok {
			raw = filteredStream{RawStream: raw, ctx: ctx}
		}
		return fn(ctx, raw)
	}
}
