package web

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/password"
	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/observe"
)

const sourceLocal = "local"

// Lifetimes are how long the links and steps the pages hand out stay valid; a zero field takes
// its default (DefaultLifetimes).
type Lifetimes struct {
	Invite, Reset, MagicLink, TOTPEnrol time.Duration
}

// DefaultLifetimes are the Lifetimes a zero field takes.
var DefaultLifetimes = Lifetimes{Invite: 72 * time.Hour, Reset: 30 * time.Minute, MagicLink: 5 * time.Minute, TOTPEnrol: 15 * time.Minute}

// Or is l with each zero field taken from DefaultLifetimes.
func (l Lifetimes) Or() Lifetimes {
	d := DefaultLifetimes
	return Lifetimes{Invite: orDuration(l.Invite, d.Invite), Reset: orDuration(l.Reset, d.Reset),
		MagicLink: orDuration(l.MagicLink, d.MagicLink), TOTPEnrol: orDuration(l.TOTPEnrol, d.TOTPEnrol)}
}

func orDuration(v, d time.Duration) time.Duration {
	if v > 0 {
		return v
	}
	return d
}

// ErrNoDirectory is a change asked of Accounts with no Directory.
var ErrNoDirectory = errors.New("web: this app keeps no user accounts")

// ErrNoBindings is a role given through Accounts with no Stores.Bindings to keep it in.
var ErrNoBindings = errors.New("web: this app keeps no role bindings, so it cannot give a user a role")

// Accounts changes users the way every page, command and the command line must: the password
// Policy applies, and a changed credential or role gets a new stamp and ends the user's other
// sessions. Sessions may be nil, as on the command line; Forget drops a cached stamp.
type Accounts struct {
	Directory identity.AccountStore
	Sessions  *identity.Sessions
	Policy    password.Policy
	Forget    func(userID string)
	Now       func() time.Time
	// Stores keeps roles as role bindings; without Bindings no user holds a role. Delete also
	// drops the user's factors, passkeys, tokens, bindings and memberships.
	Stores identity.Stores
	// Grants, when set, loses every resource grant of a deleted user or team in the unit of the
	// delete; leave it nil for an engine outside the database and revoke on the *.deleted events.
	Grants authz.Writer
	Hooks  *identity.Hooks
	// Changed runs after roles, teams or grants change, such as to drop cached decisions.
	Changed func()
	// Breaches, when set, refuses a new password found in a breach; an error from it is logged
	// and the password is let through.
	Breaches password.Breaches
	// Notify, when set, tells the user that a credential changed: one of the Changed* names.
	Notify func(ctx context.Context, u identity.User, change string)
	// AdminRole is the role the last enabled holder of which may not be disabled, deleted or
	// demoted; empty refuses every such change with ErrNoAdminRole.
	AdminRole string
	// Guard decides who may change what; Authorize asks it. Nil lets every caller through, so
	// only code that checked the caller itself builds Accounts without one.
	Guard Guard
	// Lifetimes are how long an invite and the other links stay valid.
	Lifetimes Lifetimes
	// SingleFactorMin is the shortest password of a user with no second factor; below
	// password.SingleFactorMin it is raised to it.
	SingleFactorMin int
	// SecondFactor reports whether userID must give a second factor after the password; nil
	// asks Stores for a TOTP factor or a passkey.
	SecondFactor func(ctx context.Context, userID string) (bool, error)
	// TempPasswordTTL is how long a password set with MustChange signs in; 0 is 72 hours.
	TempPasswordTTL time.Duration
}

// NewAccounts is the one way Accounts is built: dir and st are where users live, grants loses a
// deleted user's grants in the delete's unit, and every hook comes from o.
func NewAccounts(o Options, dir identity.AccountStore, st identity.Stores, grants authz.Writer) *Accounts {
	return &Accounts{Directory: dir, Sessions: o.Sessions, Policy: o.Policy, Forget: o.Forget, Now: o.Now,
		Stores: st, Grants: grants, Hooks: o.Hooks, Changed: o.Changed, Breaches: o.Breaches, AdminRole: o.AdminRole,
		TempPasswordTTL: o.TempPasswordTTL, Guard: o.Guard, Lifetimes: o.Lifetimes, SingleFactorMin: o.SingleFactorMin}
}

// What changed, as Accounts.Notify is told.
const (
	ChangedPassword = "password"
	ChangedMFA      = "mfa"
	ChangedPasskey  = "passkey"
	ChangedToken    = "token"
	ChangedEmail    = "email"
)

// How a passkey changed, as PasskeysChanged is told; the values are CAEP change_type values.
const (
	PasskeyCreated = "create"
	PasskeyDeleted = "delete"
)

// ErrIdPPassword is a local password for an account that signs in through its OpenID Provider.
var ErrIdPPassword = errors.New("web: this account signs in through its identity provider and cannot have a local password")

// ErrServiceAccount is a password, sign-in source or second factor for a service account, which
// signs in only with access tokens.
var ErrServiceAccount = errors.New("web: a service account signs in only with access tokens, so it takes no password, sign-in source, second factor or passkey")

// ErrProfileManaged is a profile change to an account whose profile its OpenID Provider keeps.
var ErrProfileManaged = errors.New("web: this account's profile comes from its identity provider; change it there")

func (a *Accounts) emit(ctx context.Context, typ, userID string, data map[string]any) {
	actor, _ := kernel.PrincipalFrom(ctx)
	a.Hooks.Emit(ctx, identity.Event{Type: typ, Actor: actor, User: userID, At: a.now(), Data: data})
}

func (a *Accounts) changed(ctx context.Context) {
	if a.Changed != nil {
		identity.AfterCommit(ctx, func(context.Context) { a.Changed() })
	}
}

// Roles is the roles given to u itself, not through a team, sorted.
func (a *Accounts) Roles(ctx context.Context, u identity.User) ([]string, error) {
	if a.Stores.Bindings == nil {
		return []string{}, nil
	}
	bs, err := a.Stores.Bindings.Bindings(ctx, identity.SubjectUser, u.ID)
	if err != nil {
		return nil, err
	}
	out := []string{}
	for _, b := range bs {
		out = append(out, b.Role)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// Holds reports whether u is enabled and holds role, directly or through a team.
func (a *Accounts) Holds(ctx context.Context, u identity.User, role string) (bool, error) {
	if u.Disabled {
		return false, nil
	}
	if a.Stores.Bindings == nil {
		return false, nil
	}
	roles, err := a.Stores.Bindings.RolesOf(ctx, u.ID)
	return slices.Contains(roles, role), err
}

func (a *Accounts) bindRoles(ctx context.Context, userID string, roles []string) error {
	old, err := a.Stores.Bindings.Bindings(ctx, identity.SubjectUser, userID)
	if err != nil {
		return err
	}
	keep := map[string]bool{}
	for _, r := range roles {
		if r != "" {
			keep[r] = true
		}
	}
	for _, b := range old {
		if keep[b.Role] {
			delete(keep, b.Role)
			continue
		}
		if err := a.Stores.Bindings.Unbind(ctx, b); err != nil {
			return err
		}
	}
	for r := range keep {
		if err := a.Stores.Bindings.Bind(ctx, identity.RoleBinding{SubjectKind: identity.SubjectUser, SubjectID: userID, Role: r}); err != nil {
			return err
		}
	}
	a.changed(ctx)
	return nil
}

func (a *Accounts) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

func (a *Accounts) dir() (identity.AccountStore, error) {
	if a == nil || a.Directory == nil {
		return nil, ErrNoDirectory
	}
	return a.Directory, nil
}

// PasswordPolicy is the Policy a new password of userID meets: Min is raised to
// password.SingleFactorMin unless userID signs in with a second factor; "" is a new user.
func (a *Accounts) PasswordPolicy(ctx context.Context, userID string) (password.Policy, error) {
	p := a.Policy
	if userID != "" {
		two, err := a.secondFactor(ctx, userID)
		if err != nil || two {
			return p, err
		}
	}
	p.Min = max(p.MinLen(), a.singleFactorMin())
	return p, nil
}

func (a *Accounts) singleFactorMin() int { return max(a.SingleFactorMin, password.SingleFactorMin) }

func (a *Accounts) shortPassword(pw string) bool {
	return utf8.RuneCountInString(pw) < a.singleFactorMin()
}

func (a *Accounts) secondFactor(ctx context.Context, userID string) (bool, error) {
	if a.SecondFactor != nil {
		return a.SecondFactor(ctx, userID)
	}
	if a.Stores.MFA != nil {
		_, err := a.Stores.MFA.Factor(ctx, userID, identity.FactorTOTP)
		if err == nil || !errors.Is(err, identity.ErrNoFactor) {
			return err == nil, err
		}
	}
	if a.Stores.Passkeys == nil {
		return false, nil
	}
	have, err := a.Stores.Passkeys.List(ctx, userID)
	return len(have) > 0, err
}

// CheckPassword is why pw may not be u's password, or nil: PasswordPolicy, then Breaches.
func (a *Accounts) CheckPassword(ctx context.Context, pw string, u identity.User) error {
	p, err := a.PasswordPolicy(ctx, u.ID)
	if err != nil {
		return err
	}
	if err := password.Check(pw, p, u.Login, u.Email, u.Name); err != nil {
		return err
	}
	if a.Breaches == nil {
		return nil
	}
	breached, err := a.Breaches.Breached(ctx, pw)
	switch {
	case err != nil:
		observe.Log(ctx).Warn("web: the breached-password check is unavailable; the password was let through", "err", err)
	case breached:
		return password.ErrBreached
	}
	return nil
}

func (a *Accounts) notify(ctx context.Context, u identity.User, change string) {
	if a.Notify != nil {
		identity.AfterCommit(ctx, func(ctx context.Context) { a.Notify(ctx, u, change) })
	}
}

// NotifyChange tells user userID that change happened to their credentials, when Notify is set.
func (a *Accounts) NotifyChange(ctx context.Context, userID, change string) {
	if a.Notify == nil || a.Directory == nil {
		return
	}
	if u, err := a.Directory.Get(ctx, userID); err == nil {
		a.notify(ctx, u, change)
	}
}

// Create stores u with roles and, unless pw is "", the password pw. ID, Kind, Source, Stamp,
// Created and Updated are filled when empty.
func (a *Accounts) Create(ctx context.Context, u identity.User, pw string, roles []string) (_ identity.User, err error) {
	dir, err := a.dir()
	if err != nil {
		return identity.User{}, err
	}
	if u.Login == "" {
		return identity.User{}, errors.New("web: a user needs a login")
	}
	if u.Kind == identity.Service && pw != "" {
		return identity.User{}, ErrServiceAccount
	}
	if err := a.authorize(ctx, ActCreateUser, Target{Kind: TargetUser, ID: u.Login, Roles: roles}); err != nil {
		return identity.User{}, err
	}
	if err := checkTexts(u); err != nil {
		return identity.User{}, err
	}
	if pw != "" {
		if err := a.CheckPassword(ctx, pw, u); err != nil {
			return identity.User{}, err
		}
	}
	if u.ID == "" {
		u.ID = identity.NewID()
	}
	if u.Kind == "" {
		u.Kind = identity.Person
	}
	if u.Source == "" {
		u.Source = sourceLocal
	}
	u.Stamp = identity.NewStamp()
	now := a.now()
	u.Created, u.Updated = now, now
	u.MustChangeSince = time.Time{}
	if u.MustChange && pw != "" {
		u.MustChangeSince = now
	}
	u.ShortPassword = pw != "" && a.shortPassword(pw)
	if u.Kind == identity.Service {
		if u.Owner, err = a.ownerFor(ctx, dir, u.Owner); err != nil {
			return identity.User{}, err
		}
	}
	if a.Stores.Bindings == nil && slices.ContainsFunc(roles, func(r string) bool { return r != "" }) {
		return identity.User{}, ErrNoBindings
	}
	if a.Hooks != nil && a.Hooks.BeforeUserCreated != nil {
		if err := a.Hooks.BeforeUserCreated(ctx, &u); err != nil {
			return identity.User{}, err
		}
	}
	ctx, end := identity.Atomic(ctx)
	defer end(&err)
	if err := dir.Create(ctx, u); err != nil {
		return identity.User{}, err
	}
	if err := a.finishCreate(ctx, dir, u.ID, pw, roles); err != nil {
		_ = dir.Delete(ctx, u.ID)
		return identity.User{}, err
	}
	a.emit(ctx, identity.EventUserCreated, u.ID, map[string]any{"login": u.Login, "kind": string(u.Kind), "source": u.Source})
	return u, nil
}

func (a *Accounts) ownerFor(ctx context.Context, dir identity.AccountStore, named string) (string, error) {
	if p, ok := kernel.PrincipalFrom(ctx); named == "" && ok && p.Kind == kernel.User {
		named = p.ID
	}
	if named == "" {
		return "", nil
	}
	_, err := dir.Get(ctx, named)
	if errors.Is(err, identity.ErrNoUser) {
		return "", nil
	}
	return named, err
}

func (a *Accounts) finishCreate(ctx context.Context, dir identity.AccountStore, id, pw string, roles []string) error {
	if pw != "" {
		phc, err := password.Hash(pw)
		if err != nil {
			return err
		}
		if err := dir.SetPassword(ctx, id, phc); err != nil {
			return err
		}
	}
	if a.Stores.Bindings != nil && len(roles) > 0 {
		return a.bindRoles(ctx, id, roles)
	}
	return nil
}

// SetPassword gives u the password pw and a new stamp, sets MustChange to mustChange, and ends
// every session of u's but the one whose handle is keep. A user from an OpenID Provider is
// ErrIdPPassword.
func (a *Accounts) SetPassword(ctx context.Context, u identity.User, pw string, mustChange bool, keep string) (identity.User, error) {
	return a.setPassword(ctx, ActSetPassword, u, pw, mustChange, keep)
}

func (a *Accounts) setPassword(ctx context.Context, act Action, u identity.User, pw string, mustChange bool, keep string) (_ identity.User, err error) {
	dir, err := a.dir()
	if err != nil {
		return identity.User{}, err
	}
	if u.Kind == identity.Service {
		return identity.User{}, ErrServiceAccount
	}
	if strings.HasPrefix(u.Source, oidcSource) {
		return identity.User{}, ErrIdPPassword
	}
	if err := a.authorize(ctx, act, UserTarget(u.ID)); err != nil {
		return identity.User{}, err
	}
	if err := a.CheckPassword(ctx, pw, u); err != nil {
		return identity.User{}, err
	}
	phc, err := password.Hash(pw)
	if err != nil {
		return identity.User{}, err
	}
	ctx, end := identity.Atomic(ctx)
	defer end(&err)
	if err := dir.SetPassword(ctx, u.ID, phc); err != nil {
		return identity.User{}, err
	}
	if err := dir.DropResets(ctx, u.ID); err != nil {
		return identity.User{}, err
	}
	u, err = a.restamp(ctx, u.ID, keep, func(u *identity.User) error {
		u.MustChange, u.MustChangeSince = mustChange, time.Time{}
		if mustChange {
			u.MustChangeSince = a.now()
		}
		u.ShortPassword = a.shortPassword(pw)
		return nil
	})
	if err == nil {
		a.emit(ctx, identity.EventCredentialChanged, u.ID, map[string]any{"credential": "password"})
		a.notify(ctx, u, ChangedPassword)
	}
	return u, err
}

// ChangePassword is the user userID changing their own password: current must be right. Every
// other session of theirs ends; the one whose handle is keep stays signed in.
func (a *Accounts) ChangePassword(ctx context.Context, userID, current, pw, keep string) error {
	dir, err := a.dir()
	if err != nil {
		return err
	}
	u, err := dir.Get(ctx, userID)
	if err != nil {
		return err
	}
	if ctx, err = a.Authorize(ctx, ActOwn, UserTarget(userID)); err != nil {
		return err
	}
	if _, err := identity.Authenticate(ctx, dir, dir, u.Login, current); err != nil {
		return err
	}
	_, err = a.setPassword(ctx, ActOwn, u, pw, false, keep)
	return err
}

// UserChange is what Accounts.Update changes of a user; a nil field, or one that already has its
// value, stays as it is whatever happens meanwhile. ExpiresAt pointing at the zero time clears the
// expiry; Roles replaces the roles given to the user itself.
type UserChange struct {
	Login, Name, Email, Locale, ZoneInfo *string
	EmailVerified, MustChange, Disabled  *bool
	ExpiresAt                            *time.Time
	Roles                                *[]string

	verified string
}

func unchanged[T comparable](v *T, now T) *T {
	if v != nil && *v == now {
		return nil
	}
	return v
}

func (c UserChange) against(u identity.User, roles []string) UserChange {
	c.verified = u.Email
	if c.Email != nil {
		c.verified = *c.Email
	}
	c.Login, c.Name, c.Email = unchanged(c.Login, u.Login), unchanged(c.Name, u.Name), unchanged(c.Email, u.Email)
	c.Locale, c.ZoneInfo = unchanged(c.Locale, u.Locale), unchanged(c.ZoneInfo, u.ZoneInfo)
	c.Disabled = unchanged(c.Disabled, u.Disabled)
	if c.Email == nil {
		c.EmailVerified = unchanged(c.EmailVerified, u.EmailVerified)
	}
	if c.MustChange != nil && *c.MustChange && u.Kind == identity.Service {
		c.MustChange = new(bool)
	}
	c.MustChange = unchanged(c.MustChange, u.MustChange)
	if c.ExpiresAt != nil && (c.ExpiresAt.IsZero() && u.ExpiresAt == nil || u.ExpiresAt != nil && u.ExpiresAt.Equal(*c.ExpiresAt)) {
		c.ExpiresAt = nil
	}
	if c.Roles != nil {
		want := slices.Compact(slices.DeleteFunc(slices.Sorted(slices.Values(*c.Roles)), func(r string) bool { return r == "" }))
		if c.Roles = &want; slices.Equal(want, roles) {
			c.Roles = nil
		}
	}
	return c
}

func (c UserChange) empty() bool {
	c.verified = ""
	return c == UserChange{}
}

func (c UserChange) sooner(now *time.Time) bool {
	return c.ExpiresAt != nil && !c.ExpiresAt.IsZero() && (now == nil || c.ExpiresAt.Before(*now))
}

func (c UserChange) later(now *time.Time) bool { return c.ExpiresAt != nil && !c.sooner(now) }

func (c UserChange) actions(u identity.User) []Action {
	var out []Action
	if c.Disabled != nil && *c.Disabled {
		out = append(out, ActDisableUser)
	}
	if c.Disabled != nil && !*c.Disabled || c.later(u.ExpiresAt) {
		out = append(out, ActEnableUser)
	}
	if c.Login != nil || c.Email != nil {
		out = append(out, ActChangeLogin)
	}
	if c.Roles != nil {
		out = append(out, ActSetRoles)
	}
	if len(out) == 0 || c.Name != nil || c.Locale != nil || c.ZoneInfo != nil || c.EmailVerified != nil || c.MustChange != nil || c.sooner(u.ExpiresAt) {
		out = append(out, ActUpdateUser)
	}
	return out
}

func (c UserChange) roleTarget(id string) Target {
	return Target{Kind: TargetUser, ID: id, Roles: *c.Roles, RolesSet: true}
}

func (c UserChange) apply(u *identity.User) error {
	if c.Email != nil && *c.Email != u.Email {
		u.EmailVerified = false
	}
	for _, f := range []struct{ to, from *string }{{&u.Login, c.Login}, {&u.Name, c.Name}, {&u.Email, c.Email}} {
		if f.from == nil {
			continue
		}
		if err := identity.CheckText(*f.from); err != nil {
			return err
		}
		*f.to = *f.from
	}
	if c.Locale != nil {
		u.Locale = *c.Locale
	}
	if c.ZoneInfo != nil {
		u.ZoneInfo = *c.ZoneInfo
	}
	if c.EmailVerified != nil && u.Email == c.verified {
		u.EmailVerified = *c.EmailVerified
	}
	if c.MustChange != nil && u.MustChange != *c.MustChange {
		u.MustChange, u.MustChangeSince = *c.MustChange, time.Time{}
	}
	if c.ExpiresAt != nil {
		u.ExpiresAt = nil
		if at := *c.ExpiresAt; !at.IsZero() {
			u.ExpiresAt = &at
		}
	}
	if c.Disabled != nil {
		u.Disabled = *c.Disabled
		u.Pending = u.Pending && u.Disabled
	}
	return nil
}

// Update makes change to user id as it is now, under a new stamp when Roles or Disabled changed,
// and ends its sessions then. Disabling or expiring the caller is ErrSelf; disabling, expiring or
// demoting the last enabled administrator is ErrLastAdmin.
func (a *Accounts) Update(ctx context.Context, id string, change UserChange) (identity.User, error) {
	return a.update(ctx, id, change, "")
}

func (a *Accounts) update(ctx context.Context, id string, change UserChange, as Action) (_ identity.User, err error) {
	dir, err := a.dir()
	if err != nil {
		return identity.User{}, err
	}
	if change.Roles != nil && a.Stores.Bindings == nil {
		return identity.User{}, ErrNoBindings
	}
	seen, err := dir.Get(ctx, id)
	if err != nil {
		return identity.User{}, err
	}
	var held []string
	if change.Roles != nil {
		if held, err = a.Roles(ctx, seen); err != nil {
			return identity.User{}, err
		}
	}
	change = change.against(seen, held)
	acts := change.actions(seen)
	if as != "" {
		acts = []Action{as}
	}
	for _, act := range acts {
		t := UserTarget(id)
		if act == ActSetRoles {
			t = change.roleTarget(id)
		}
		if err := a.authorize(ctx, act, t); err != nil {
			return identity.User{}, err
		}
	}
	if err := change.apply(&seen); err != nil {
		return identity.User{}, err
	}
	ctx, end := identity.Atomic(ctx)
	defer end(&err)
	write := func(ctx context.Context) error {
		seen, err = a.write(ctx, dir, id, change)
		return err
	}
	if change.Disabled != nil || change.ExpiresAt != nil || change.Roles != nil {
		err = a.AdminChange(ctx, write)
	} else {
		err = write(ctx)
	}
	if err != nil {
		return identity.User{}, err
	}
	if change.Disabled != nil {
		a.changed(ctx)
	}
	event, data := identity.EventUserUpdated, map[string]any(nil)
	switch {
	case change.Disabled != nil && seen.Disabled:
		event = identity.EventUserDisabled
	case change.Disabled != nil:
		event = identity.EventUserEnabled
	}
	if change.Roles != nil {
		data = map[string]any{"roles": *change.Roles}
	}
	a.emit(ctx, event, id, data)
	return seen, nil
}

func (a *Accounts) write(ctx context.Context, dir identity.AccountStore, id string, change UserChange) (identity.User, error) {
	if change.Disabled != nil && *change.Disabled {
		if err := a.checkGone(ctx, id); err != nil {
			return identity.User{}, err
		}
	}
	if change.ExpiresAt != nil {
		now, err := dir.Get(ctx, id)
		if err != nil {
			return identity.User{}, err
		}
		if change.sooner(now.ExpiresAt) {
			err = a.checkExpiring(ctx, id)
		} else {
			err = a.authorize(ctx, ActEnableUser, UserTarget(id))
		}
		if err != nil {
			return identity.User{}, err
		}
	}
	if change.Roles != nil {
		if err := a.authorize(ctx, ActSetRoles, change.roleTarget(id)); err != nil {
			return identity.User{}, err
		}
		if role := a.adminRole(); !slices.Contains(*change.Roles, role) {
			held, err := a.Roles(ctx, identity.User{ID: id})
			if err != nil {
				return identity.User{}, err
			}
			if slices.Contains(held, role) {
				if err := a.CheckUnbind(ctx, identity.RoleBinding{SubjectKind: identity.SubjectUser, SubjectID: id, Role: role}); err != nil {
					return identity.User{}, err
				}
			}
		}
		if err := a.bindRoles(ctx, id, *change.Roles); err != nil {
			return identity.User{}, err
		}
	}
	if change.Email != nil || change.Login != nil {
		if err := dir.DropResets(ctx, id); err != nil {
			return identity.User{}, err
		}
	}
	if change.Disabled != nil || change.Roles != nil {
		return a.restamp(ctx, id, "", change.apply)
	}
	return dir.Edit(ctx, id, func(u *identity.User) error {
		u.Updated = a.now()
		return change.apply(u)
	})
}

// SetRoles is Update changing only the roles given to u itself.
func (a *Accounts) SetRoles(ctx context.Context, u identity.User, roles []string) (identity.User, error) {
	return a.Update(ctx, u.ID, UserChange{Roles: &roles})
}

// FactorsChanged gives u a new stamp after a change to its second factors and ends every
// session of u's but the one whose handle is keep.
func (a *Accounts) FactorsChanged(ctx context.Context, u identity.User, keep string) (_ identity.User, err error) {
	if _, err := a.dir(); err != nil {
		return identity.User{}, err
	}
	if err := a.authorize(ctx, ActOwn, UserTarget(u.ID)); err != nil {
		return identity.User{}, err
	}
	ctx, end := identity.Atomic(ctx)
	defer end(&err)
	u, err = a.restampFactors(ctx, u.ID, keep)
	if err == nil {
		a.emit(ctx, identity.EventCredentialChanged, u.ID, map[string]any{"credential": "mfa"})
		a.notify(ctx, u, ChangedMFA)
	}
	return u, err
}

// PasskeysChanged gives u a new stamp after passkey p was created or deleted, as change says, and
// ends every session of u's but the one whose handle is keep.
func (a *Accounts) PasskeysChanged(ctx context.Context, u identity.User, keep, change string, p identity.Passkey) (_ identity.User, err error) {
	if _, err := a.dir(); err != nil {
		return identity.User{}, err
	}
	if err := a.authorize(ctx, ActOwn, UserTarget(u.ID)); err != nil {
		return identity.User{}, err
	}
	ctx, end := identity.Atomic(ctx)
	defer end(&err)
	u, err = a.restampFactors(ctx, u.ID, keep)
	if err == nil {
		a.emit(ctx, identity.EventCredentialChanged, u.ID, map[string]any{"credential": "passkey", "change": change,
			"attachment": p.Attachment, "transports": slices.Clone(p.Transports)})
		a.notify(ctx, u, ChangedPasskey)
	}
	return u, err
}

func (a *Accounts) restampFactors(ctx context.Context, id, keep string) (identity.User, error) {
	var left bool
	if _, err := a.Directory.Password(ctx, id); err == nil {
		two, err := a.secondFactor(ctx, id)
		if err != nil {
			return identity.User{}, err
		}
		left = !two
	} else if !errors.Is(err, identity.ErrNoPassword) {
		return identity.User{}, err
	}
	return a.restamp(ctx, id, keep, func(u *identity.User) error {
		if left && u.ShortPassword && !u.MustChange && !strings.HasPrefix(u.Source, oidcSource) {
			u.MustChange, u.MustChangeSince = true, time.Time{}
		}
		return nil
	})
}

// RestampSubject gives every user a change to subject kind id reaches a new stamp, ending their
// sessions: the user, or each member of the team. Run it only after an authorized change.
func (a *Accounts) RestampSubject(ctx context.Context, kind identity.SubjectKind, id string) error {
	ids := []string{id}
	if kind == identity.SubjectTeam {
		if a.Stores.Teams == nil {
			return nil
		}
		members, err := a.Stores.Teams.Members(ctx, id)
		if err != nil {
			return err
		}
		ids = ids[:0]
		for _, m := range members {
			ids = append(ids, m.UserID)
		}
	}
	return a.restampUsers(ctx, ids)
}

func (a *Accounts) restampUsers(ctx context.Context, ids []string) error {
	a.changed(ctx)
	for _, id := range slices.Sorted(slices.Values(ids)) {
		if _, err := a.restamp(ctx, id, "", nil); err != nil && !errors.Is(err, identity.ErrNoUser) {
			return err
		}
	}
	return nil
}

// Delete removes user id with what Stores and Grants hold of it, ends its sessions and leaves its
// sign-in source links as tombstones. The caller's own account is ErrSelf, and the last enabled
// administrator is ErrLastAdmin.
func (a *Accounts) Delete(ctx context.Context, id string) (err error) {
	dir, err := a.dir()
	if err != nil {
		return err
	}
	if err := a.authorize(ctx, ActDeleteUser, UserTarget(id)); err != nil {
		return err
	}
	ctx, end := identity.Atomic(ctx)
	defer end(&err)
	if _, err := dir.Get(ctx, id); err != nil {
		return err
	}
	err = a.AdminChange(ctx, func(ctx context.Context) error {
		if err := a.checkGone(ctx, id); err != nil {
			return err
		}
		if err := a.cascade(ctx, id); err != nil {
			return fmt.Errorf("web: delete what user %s holds: %w", id, err)
		}
		return dir.Delete(ctx, id)
	})
	if err != nil {
		return err
	}
	a.forget(ctx, id)
	a.changed(ctx)
	if err := a.endSessions(ctx, id, "", ""); err != nil {
		return err
	}
	a.emit(ctx, identity.EventUserDeleted, id, nil)
	return nil
}

func (a *Accounts) cascade(ctx context.Context, id string) error {
	st := a.Stores
	if st.MFA != nil {
		if err := st.MFA.DeleteFactors(ctx, id); err != nil {
			return err
		}
	}
	if st.Passkeys != nil {
		if _, err := st.Passkeys.DeleteAll(ctx, id); err != nil {
			return err
		}
	}
	if st.Tokens != nil {
		if _, err := st.Tokens.DeleteTokens(ctx, id); err != nil {
			return err
		}
	}
	if st.Notices != nil {
		if _, err := st.Notices.DeleteNotices(ctx, id); err != nil {
			return err
		}
	}
	if st.Bindings != nil {
		bs, err := st.Bindings.Bindings(ctx, identity.SubjectUser, id)
		if err != nil {
			return err
		}
		for _, b := range bs {
			if err := st.Bindings.Unbind(ctx, b); err != nil {
				return err
			}
		}
	}
	if st.Teams != nil {
		teams, err := st.Teams.TeamsOf(ctx, id)
		if err != nil {
			return err
		}
		for _, t := range teams {
			if err := st.Teams.RemoveMember(ctx, t.ID, id); err != nil {
				return err
			}
		}
	}
	if a.Grants == nil {
		return nil
	}
	return RevokeGrantsOf(ctx, a.Grants, identity.SubjectUser, id)
}

// RevokeGrantsOf revokes every resource grant g holds for subject kind id; it stops at the first error.
func RevokeGrantsOf(ctx context.Context, g authz.Writer, kind identity.SubjectKind, id string) error {
	var all []authz.Tuple
	q := authz.TupleQuery{Subject: authz.Entity{Type: string(kind), ID: id}, Page: authz.Page{Limit: 1000}}
	for {
		tuples, next, err := g.Tuples(ctx, q)
		if err != nil {
			return err
		}
		all = append(all, tuples...)
		if next == "" {
			break
		}
		q.Page.Token = next
	}
	for _, t := range all {
		if err := g.Revoke(ctx, t); err != nil {
			return err
		}
	}
	return nil
}

func (a *Accounts) restamp(ctx context.Context, id, keep string, change func(*identity.User) error) (identity.User, error) {
	u, err := a.Directory.Edit(ctx, id, func(u *identity.User) error {
		u.Stamp, u.Updated = identity.NewStamp(), a.now()
		if change == nil {
			return nil
		}
		return change(u)
	})
	if err != nil {
		return identity.User{}, err
	}
	a.forget(ctx, id)
	return u, a.endSessions(ctx, id, keep, u.Stamp)
}

func (a *Accounts) forget(ctx context.Context, id string) {
	if a.Forget != nil {
		identity.AfterCommit(ctx, func(context.Context) { a.Forget(id) })
	}
}

func (a *Accounts) endSessions(ctx context.Context, userID, keep, stamp string) error {
	if a.Sessions == nil {
		return nil
	}
	p := kernel.Principal{Kind: kernel.User, ID: userID}
	list, err := a.Sessions.Store.BySubject(ctx, p)
	if err != nil {
		return err
	}
	restamp := func(ctx context.Context, sess identity.Session) error {
		if r, ok := a.Sessions.Store.(identity.SessionRestamper); ok {
			return r.Restamp(ctx, sess.ID, stamp)
		}
		sess.Stamp = stamp
		return a.Sessions.Store.Put(ctx, sess)
	}
	for _, sess := range list {
		if keep != "" && sess.Handle() == keep {
			if err := restamp(ctx, sess); err != nil {
				return err
			}
			continue
		}
		if err := a.Sessions.Store.Delete(ctx, sess.ID); err != nil {
			return err
		}
	}
	return nil
}

// Invite stores a single-use invite for login with roles, valid Lifetimes.Invite, and returns its token.
func (a *Accounts) Invite(ctx context.Context, login string, roles []string) (string, time.Time, error) {
	dir, err := a.dir()
	if err != nil {
		return "", time.Time{}, err
	}
	if login == "" {
		return "", time.Time{}, errors.New("web: an invite needs a login")
	}
	if err := a.authorize(ctx, ActInvite, Target{Kind: TargetInvite, ID: login, Roles: roles}); err != nil {
		return "", time.Time{}, err
	}
	if _, err := dir.ByLogin(ctx, login); err == nil {
		return "", time.Time{}, identity.ErrLoginTaken
	} else if !errors.Is(err, identity.ErrNoUser) {
		return "", time.Time{}, err
	}
	token, err := newToken()
	if err != nil {
		return "", time.Time{}, err
	}
	expires := a.now().Add(a.Lifetimes.Or().Invite)
	if err := dir.PutInvite(ctx, identity.Invite{TokenHash: sha256.Sum256([]byte(token)), Login: login, Roles: roles, Expires: expires}); err != nil {
		return "", time.Time{}, err
	}
	return token, expires, nil
}

// Accept spends the invite token on a new local account with the password pw. The password
// and the login are checked first, so a refused password leaves the invite unspent.
func (a *Accounts) Accept(ctx context.Context, token, pw string) (identity.User, error) {
	dir, err := a.dir()
	if err != nil {
		return identity.User{}, err
	}
	inv, err := dir.ConsumeInvite(ctx, sha256.Sum256([]byte(token)), a.now())
	if err != nil {
		return identity.User{}, err
	}
	u := identity.User{Login: inv.Login}
	if err := a.CheckPassword(ctx, pw, u); err != nil {
		inv.Used = time.Time{}
		if perr := dir.PutInvite(ctx, inv); perr != nil {
			return identity.User{}, fmt.Errorf("%w; the invite could not be restored: %v", err, perr)
		}
		return identity.User{}, err
	}
	return a.Create(ctx, u, pw, inv.Roles)
}

func newToken() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

// TemporaryPassword is a random password that meets any Policy, for a reset by an administrator.
func TemporaryPassword() (string, error) {
	var b [18]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

func checkTexts(u identity.User) error {
	for _, f := range []string{u.Login, u.Name, u.Email} {
		if err := identity.CheckText(f); err != nil {
			return err
		}
	}
	return nil
}

const defaultTempPasswordTTL = 72 * time.Hour

// TempPasswordExpired reports whether u signs in with a temporary password, one set with
// MustChange, older than TempPasswordTTL. MustChange with no MustChangeSince keeps u's own password,
// which never expires.
func (a *Accounts) TempPasswordExpired(u identity.User) bool {
	if !u.MustChange || u.MustChangeSince.IsZero() {
		return false
	}
	ttl := a.TempPasswordTTL
	if ttl <= 0 {
		ttl = defaultTempPasswordTTL
	}
	return a.now().Sub(u.MustChangeSince) > ttl
}
