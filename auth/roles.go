package auth

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/backend"
	"github.com/tradalab/scorix/auth/internal/web"
	"github.com/tradalab/scorix/auth/internal/webauth"
	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/logger"
)

func (c WebAuth) roleSource() backend.RoleSource {
	if len(c.ClaimRoles) == 0 {
		return nil
	}
	m, _ := c.roleMapping()
	claim := c.RolesClaim
	return func(ctx context.Context, user string) []string {
		p, ok := kernel.PrincipalFrom(ctx)
		if !ok || p.ID != user {
			return nil
		}
		return webauth.ClaimRoles(ctx, m, claim)
	}
}

func (a *appAuth) recordClaimRoles(ctx context.Context, s identity.Session) {
	w := a.web()
	rec, ok := w.dir.(identity.ClaimRoleRecorder)
	if !ok || s.Principal.Kind != kernel.User || w.claimRoles == nil || s.Issuer() == "" {
		return
	}
	held := kernel.WithPrincipal(identity.WithGroupsFrom(ctx, s.Issuer(), s.Groups), s.Principal)
	roles := append([]string{}, w.claimRoles(held, s.Principal.ID)...)
	if err := rec.SetClaimRoles(ctx, s.Principal.ID, roles); err != nil {
		logger.Warn("scorix web: could not record the roles a sign-in's groups map to", "user", s.Principal.ID, "error", err)
	}
}

func (c WebAuth) roleMapping() (webauth.Mapping, error) {
	sources := make([]webauth.Source, 0, len(c.Providers))
	for _, p := range c.Providers {
		sources = append(sources, webauth.Source{Name: p.Name, Issuer: p.Issuer})
	}
	return webauth.NewMapping(c.ClaimRoles, sources)
}

func (a *appAuth) checkClaimRoles(c WebAuth) error {
	roles, _ := a.declaredRoles()
	var errs []error
	groups := make([]string, 0, len(c.ClaimRoles))
	for g := range c.ClaimRoles {
		groups = append(groups, g)
	}
	sort.Strings(groups)
	for _, g := range groups {
		for _, r := range c.ClaimRoles[g] {
			if !slices.ContainsFunc(roles, func(d authz.Role) bool { return d.Name == r }) {
				errs = append(errs, fmt.Errorf("scorix web: SCORIX_WEB_ROLES gives group %q the role %q, which the app does not declare", g, r))
			}
		}
	}
	return errors.Join(errs...)
}

func withPermission(r kernel.Rule, perm string) kernel.Rule {
	r.Permission = perm
	return r
}

func (a *appAuth) mayBindRoles(ctx context.Context, roles []string) error {
	return a.mayGrant(ctx, roles, kernel.Resource{})
}

func (a *appAuth) guard(ctx context.Context, acc *web.Accounts, act web.Action, t web.Target) error {
	if _, named := kernel.PrincipalFrom(ctx); !named {
		return nil
	}
	claims := a.web().cfg.claimRolesFor(true)
	switch act {
	case web.ActOwn, web.ActCreateTeam:
		return nil
	case web.ActCreateUser, web.ActInvite, web.ActBind, web.ActUnbind, web.ActRevokeInvite:
		return a.mayBindRoles(ctx, t.Roles)
	case web.ActUnblock:
		return a.mayBindRoles(ctx, claims)
	case web.ActDeleteTeam, web.ActAddMember, web.ActRemoveMember:
		return a.mayChangeTeam(ctx, acc, t.ID)
	case web.ActGrant, web.ActRevokeGrant:
		role := ""
		if len(t.Roles) == 1 {
			role = t.Roles[0]
		}
		return a.mayHandOn(ctx, authz.Tuple{Subject: authz.Entity{Type: string(t.Subject), ID: t.ID}, Relation: role,
			Resource: authz.Entity{Type: t.Resource.Type, ID: t.Resource.ID}})
	case web.ActRevokeSessions:
		return a.mayEndSessions(ctx, acc, t.ID)
	case web.ActDisableUser, web.ActRevokeTokens:
		return a.mayManage(ctx, acc, t.ID, true)
	case web.ActLink:
		if err := a.mayActAs(ctx, acc, t.ID); err != nil {
			return err
		}
		return a.mayBindRoles(ctx, claims)
	case web.ActUpdateUser, web.ActSetRoles:
		if err := a.mayManage(ctx, acc, t.ID, false); err != nil || !t.RolesSet {
			return err
		}
		return a.mayChangeRoles(ctx, acc, t.ID, t.Roles)
	case web.ActEnableUser, web.ActDeleteUser, web.ActSetPassword, web.ActResetMFA, web.ActIssueToken, web.ActChangeLogin:
		return a.mayActAs(ctx, acc, t.ID)
	case web.ActClearThrottle, web.ActUnlink:
		return a.mayManage(ctx, acc, t.ID, false)
	}
	return fault.Errorf(fault.CodeDenied, "no rule says who may %s", act)
}

func (a *appAuth) mayChangeRoles(ctx context.Context, acc *web.Accounts, userID string, roles []string) error {
	old, err := acc.Roles(ctx, identity.User{ID: userID})
	if err != nil {
		return err
	}
	var changed []string
	for _, r := range roles {
		if !slices.Contains(old, r) {
			changed = append(changed, r)
		}
	}
	for _, r := range old {
		if !slices.Contains(roles, r) {
			changed = append(changed, r)
		}
	}
	return a.mayBindRoles(ctx, changed)
}

func (c WebAuth) claimRolesFor(linked bool) []string {
	var out []string
	for group, roles := range c.ClaimRoles {
		if linked || group == "*" || strings.HasSuffix(group, "|*") {
			out = append(out, roles...)
		}
	}
	return out
}

func (a *appAuth) mayHoldClaimRoles(ctx context.Context, acc *web.Accounts, u identity.User) ([]string, error) {
	c := a.web().cfg
	if len(c.ClaimRoles) == 0 {
		return nil, nil
	}
	if u.ClaimRoles != nil {
		return append(slices.Clone(u.ClaimRoles), c.claimRolesFor(false)...), nil
	}
	lister, listed := acc.Directory.(identity.SourceLister)
	if u.Source != "local" || !listed {
		return c.claimRolesFor(true), nil
	}
	sources, err := lister.Sources(ctx, u.ID)
	if err != nil {
		return nil, err
	}
	return c.claimRolesFor(len(sources) > 0), nil
}

func (a *appAuth) mayManage(ctx context.Context, acc *web.Accounts, userID string, offboard bool) error {
	u, err := acc.Directory.Get(ctx, userID)
	if err != nil {
		return err
	}
	var roles []string
	if acc.Stores.Bindings != nil {
		if roles, err = acc.Stores.Bindings.RolesOf(ctx, userID); err != nil {
			return err
		}
	}
	claimed, err := a.mayHoldClaimRoles(ctx, acc, u)
	if err != nil {
		return err
	}
	admin := a.firstAdminRole()
	if !offboard || slices.Contains(roles, admin) || slices.Contains(claimed, admin) {
		roles = append(roles, claimed...)
	}
	if err := a.mayGrant(ctx, roles, kernel.Resource{}); err != nil {
		if fault.CodeOf(err) != fault.CodeDenied {
			return err
		}
		return fault.Errorf(fault.CodeDenied, "user %s holds a role with more than you hold, so you may not change their account", userID).
			With("user", userID)
	}
	return nil
}

func (a *appAuth) mayActAs(ctx context.Context, acc *web.Accounts, userID string) error {
	if err := a.mayManage(ctx, acc, userID, false); err != nil {
		return err
	}
	if err := a.mayCarryGrants(ctx, identity.SubjectUser, userID); err != nil {
		return err
	}
	if acc.Stores.Teams == nil {
		return nil
	}
	teams, err := acc.Stores.Teams.TeamsOf(ctx, userID)
	if err != nil {
		return err
	}
	for _, t := range teams {
		if err := a.mayCarryGrants(ctx, identity.SubjectTeam, t.ID); err != nil {
			return err
		}
	}
	return nil
}

func (a *appAuth) mayEndSessions(ctx context.Context, acc *web.Accounts, userID string) error {
	u, err := acc.Directory.Get(ctx, userID)
	if err != nil {
		return err
	}
	held, err := acc.Holds(ctx, identity.User{ID: userID}, a.firstAdminRole())
	if err != nil {
		return err
	}
	if !held {
		claimed, err := a.mayHoldClaimRoles(ctx, acc, u)
		if err != nil || !slices.Contains(claimed, a.firstAdminRole()) {
			return err
		}
	}
	return a.mayManage(ctx, acc, userID, true)
}

func (a *appAuth) mayGrant(ctx context.Context, roles []string, on kernel.Resource) error {
	declared, super := a.declaredRoles()
	for _, name := range roles {
		if name == "" {
			continue
		}
		if name == super {
			held, err := a.Superuser(ctx)
			if err != nil {
				return err
			}
			if !held {
				return fault.Errorf(fault.CodeDenied, "only a holder of the superuser role %s binds or unbinds it", name).With("role", name)
			}
			continue
		}
		i := slices.IndexFunc(declared, func(r authz.Role) bool { return r.Name == name })
		if i < 0 {
			continue
		}
		for _, perm := range declared[i].Permissions {
			err := can(ctx, perm, on)
			switch {
			case err == nil:
			case fault.CodeOf(err) == fault.CodeDenied:
				return fault.Errorf(fault.CodeDenied, "role %s holds %s, which you do not hold, so you may not grant or take it", name, perm).
					With("role", name).With("permission", perm)
			default:
				return err
			}
		}
	}
	return nil
}

func can(ctx context.Context, permission string, on kernel.Resource) error {
	if kernel.AtDevice(ctx) {
		return nil
	}
	return kernel.Can(ctx, permission, on)
}

func (a *appAuth) mayChangeTeam(ctx context.Context, acc *web.Accounts, teamID string) error {
	if acc.Stores.Bindings == nil {
		return nil
	}
	bs, err := acc.Stores.Bindings.Bindings(ctx, identity.SubjectTeam, teamID)
	if err != nil {
		return err
	}
	roles := make([]string, 0, len(bs))
	for _, b := range bs {
		roles = append(roles, b.Role)
	}
	if err := a.mayBindRoles(ctx, roles); err != nil {
		return err
	}
	return a.mayCarryGrants(ctx, identity.SubjectTeam, teamID)
}

func (a *appAuth) mayCarryGrants(ctx context.Context, kind identity.SubjectKind, id string) error {
	g := a.web().grants
	if g == nil {
		return nil
	}
	q := authz.TupleQuery{Subject: authz.Entity{Type: string(kind), ID: id}, Page: authz.Page{Limit: 1000}}
	for {
		ts, next, err := g.Tuples(ctx, q)
		if err != nil {
			return err
		}
		for _, t := range ts {
			if !t.Expires.IsZero() && !t.Expires.After(time.Now()) {
				continue
			}
			if err := a.mayHandOn(ctx, t); fault.CodeOf(err) == fault.CodeDenied {
				return fault.Errorf(fault.CodeDenied, "%s %s holds %s on %s:%s, which you may not grant: %v", kind, id, t.Relation, t.Resource.Type, t.Resource.ID, err).
					With("role", t.Relation).With("resource_type", t.Resource.Type).With("resource_id", t.Resource.ID)
			} else if err != nil {
				return err
			}
		}
		if next == "" {
			return nil
		}
		q.Page.Token = next
	}
}

func (a *appAuth) mayHandOn(ctx context.Context, t authz.Tuple) error {
	sharer, err := a.mayShare(ctx, t.Resource.Type, t.Resource.ID)
	if err != nil {
		return err
	}
	if sharer {
		if !a.shareable(t.Relation) {
			return fault.Errorf(fault.CodeDenied, "a sharer grants and revokes only %v, never %q", a.host.ShareableRoles, t.Relation).With("role", t.Relation)
		}
		return nil
	}
	return a.mayGrant(ctx, []string{t.Relation}, kernel.Resource{Type: t.Resource.Type, ID: t.Resource.ID})
}
