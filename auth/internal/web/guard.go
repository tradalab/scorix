package web

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/kernel"
)

var (
	// ErrLastAdmin is a change that would leave no enabled person holding the administrator role.
	ErrLastAdmin = errors.New("web: this would leave no enabled administrator; make another one first")
	// ErrSelf is a caller disabling or deleting their own account.
	ErrSelf = errors.New("web: you cannot disable or delete your own account; ask another administrator")
	// ErrSelfExpiry is a caller putting an expiry on their own account; it matches ErrSelf.
	ErrSelfExpiry error = selfExpiry{}
	// ErrNoTarget is a change that names no user, team, binding, grant, invite or token to act on.
	ErrNoTarget = errors.New("web: the change names nothing to act on")
	// ErrNotYours is a change to a caller's own account that names another account.
	ErrNotYours = errors.New("web: this changes only the caller's own account")
	// ErrNoAdminRole is Accounts with no AdminRole, which cannot keep an administrator.
	ErrNoAdminRole = errors.New("web: Accounts.AdminRole is empty, so no change that may drop an administrator runs")
)

// Action is what a change does to its Target, as Accounts.Authorize asks its Guard.
type Action string

// The actions a Guard is asked about. ActOwn is a caller changing their own credentials,
// profile, sessions or tokens; ActChangeLogin a new login or email, which sign-in trusts;
// ActEnableUser also covers a later expiry or none.
const (
	ActCreateUser     Action = "users:create"
	ActInvite         Action = "users:invite"
	ActUpdateUser     Action = "users:update"
	ActSetRoles       Action = "users:roles"
	ActDisableUser    Action = "users:disable"
	ActEnableUser     Action = "users:enable"
	ActChangeLogin    Action = "users:login"
	ActDeleteUser     Action = "users:delete"
	ActSetPassword    Action = "users:password"
	ActResetMFA       Action = "users:resetMfa"
	ActClearThrottle  Action = "users:clearThrottle"
	ActRevokeSessions Action = "users:revokeSessions"
	ActRevokeTokens   Action = "users:tokens:revoke"
	ActIssueToken     Action = "users:tokens:create"
	ActLink           Action = "users:link"
	ActUnlink         Action = "users:unlink"
	ActUnblock        Action = "users:unblock"
	ActRevokeInvite   Action = "invites:revoke"
	ActCreateTeam     Action = "teams:create"
	ActDeleteTeam     Action = "teams:delete"
	ActAddMember      Action = "teams:addMember"
	ActRemoveMember   Action = "teams:removeMember"
	ActBind           Action = "bindings:grant"
	ActUnbind         Action = "bindings:revoke"
	ActGrant          Action = "grants:grant"
	ActRevokeGrant    Action = "grants:revoke"
	ActOwn            Action = "own"
)

// Creates reports whether act makes its target, so the target does not exist yet.
func (act Action) Creates() bool {
	return act == ActCreateUser || act == ActInvite || act == ActCreateTeam
}

// TargetKind is what a Target names.
type TargetKind string

// The kinds of Target.
const (
	TargetUser    TargetKind = "user"
	TargetTeam    TargetKind = "team"
	TargetBinding TargetKind = "binding"
	TargetGrant   TargetKind = "grant"
	TargetInvite  TargetKind = "invite"
	TargetToken   TargetKind = "token"
	TargetBlocked TargetKind = "blocked"
)

// Target is what a change acts on. ID is a user or team id, a binding or grant subject id, an
// invite or token id (hex SHA-256), or a blocked sign-in subject; a made target names its login
// or name. Authorize fills Roles of an invite and Owner of a token from the store.
type Target struct {
	Kind    TargetKind
	ID      string
	Subject identity.SubjectKind
	// Roles are the roles handed on or taken; with RolesSet they replace a user's direct roles.
	Roles    []string
	RolesSet bool
	Resource kernel.Resource
	// Member is the user a team change adds or removes; Owner the user a token belongs to;
	// Source the sign-in source of a blocked subject.
	Member, Owner, Source string
}

// UserTarget names user id.
func UserTarget(id string) Target { return Target{Kind: TargetUser, ID: id} }

// Guard decides whether the caller in ctx may do act to t, after Authorize found t; it holds the
// rules of who may grant what, such as no one handing on a role they do not hold.
type Guard func(ctx context.Context, acc *Accounts, act Action, t Target) error

type decidedKey struct{}

type decided struct {
	parent *decided
	act    Action
	kind   TargetKind
	id     string
}

func (d *decided) has(act Action, kind TargetKind, id string) bool {
	for ; d != nil; d = d.parent {
		if d.act == act && d.kind == kind && d.id == id {
			return true
		}
	}
	return false
}

// Authorize is the one place that answers whether the caller in ctx may do act to t: t must be
// named and exist (else ErrNoTarget or the store's not-found error), then Guard decides. The ctx
// it returns lets the Accounts methods the change calls skip asking again about act to t.
func (a *Accounts) Authorize(ctx context.Context, act Action, t Target) (context.Context, error) {
	if t.Kind == "" || t.ID == "" || act == "" {
		return ctx, ErrNoTarget
	}
	t, err := a.resolve(ctx, act, t)
	if err != nil {
		return ctx, err
	}
	if p, ok := kernel.PrincipalFrom(ctx); ok && act == ActOwn {
		switch {
		case t.Kind == TargetToken && t.Owner != p.ID:
			return ctx, identity.ErrNoToken
		case t.Kind == TargetUser && t.ID != p.ID, t.Kind != TargetUser && t.Kind != TargetToken:
			return ctx, ErrNotYours
		}
	}
	if a.Guard != nil {
		if err := a.Guard(ctx, a, act, t); err != nil {
			return ctx, err
		}
	}
	parent, _ := ctx.Value(decidedKey{}).(*decided)
	return context.WithValue(ctx, decidedKey{}, &decided{parent: parent, act: act, kind: t.Kind, id: t.ID}), nil
}

func (a *Accounts) authorize(ctx context.Context, act Action, t Target) error {
	if d, _ := ctx.Value(decidedKey{}).(*decided); d.has(act, t.Kind, t.ID) {
		return nil
	}
	_, err := a.Authorize(ctx, act, t)
	return err
}

func (a *Accounts) resolve(ctx context.Context, act Action, t Target) (Target, error) {
	if act.Creates() {
		return t, nil
	}
	dir, err := a.dir()
	if err != nil {
		return t, err
	}
	switch t.Kind {
	case TargetUser:
		_, err = dir.Get(ctx, t.ID)
	case TargetTeam:
		if err = a.findTeam(ctx, t.ID); err == nil && t.Member != "" {
			_, err = dir.Get(ctx, t.Member)
		}
	case TargetBinding, TargetGrant:
		err = a.findSubject(ctx, t.Subject, t.ID)
	case TargetInvite:
		t.Roles, err = a.liveInvite(ctx, t.ID)
	case TargetToken:
		t.Owner, err = a.tokenOwner(ctx, t.ID, t.Owner)
	case TargetBlocked:
		_, err = dir.Tombstone(ctx, t.Source, t.ID)
	default:
		err = ErrNoTarget
	}
	return t, err
}

func (a *Accounts) findTeam(ctx context.Context, id string) error {
	if a.Stores.Teams == nil {
		return identity.ErrNoTeam
	}
	_, err := a.Stores.Teams.Team(ctx, id)
	return err
}

func (a *Accounts) findSubject(ctx context.Context, kind identity.SubjectKind, id string) error {
	switch kind {
	case identity.SubjectUser:
		return nil
	case identity.SubjectTeam:
		return a.findTeam(ctx, id)
	}
	return ErrNoTarget
}

func (a *Accounts) liveInvite(ctx context.Context, id string) ([]string, error) {
	hash, ok := hashOf(id)
	if !ok {
		return nil, identity.ErrNoInvite
	}
	live, err := a.Directory.Invites(ctx, a.now())
	if err != nil {
		return nil, err
	}
	for _, inv := range live {
		if inv.TokenHash == hash {
			return inv.Roles, nil
		}
	}
	return nil, identity.ErrNoInvite
}

func (a *Accounts) tokenOwner(ctx context.Context, id, want string) (string, error) {
	hash, ok := hashOf(id)
	if !ok || a.Stores.Tokens == nil {
		return "", identity.ErrNoToken
	}
	tok, err := a.Stores.Tokens.Token(ctx, hash)
	if err != nil {
		return "", err
	}
	if want != "" && tok.UserID != want {
		return "", identity.ErrNoToken
	}
	return tok.UserID, nil
}

func hashOf(id string) ([32]byte, bool) {
	raw, err := hex.DecodeString(id)
	if err != nil || len(raw) != sha256.Size {
		return [32]byte{}, false
	}
	return [32]byte(raw), true
}

type adminChange struct {
	gone  string
	drop  *identity.RoleBinding
	leave *identity.TeamMember
}

func (a *Accounts) adminRole() string { return a.AdminRole }

// AdminChange runs fn, a check that the change keeps an administrator and the write itself,
// one at a time across every process sharing Stores, so two changes cannot each see the other.
func (a *Accounts) AdminChange(ctx context.Context, fn func(context.Context) error) error {
	return identity.Serialized(ctx, a.Stores.Serial, "admins", fn)
}

// CheckUnbind is ErrLastAdmin when revoking b would leave no enabled person holding the
// administrator role, directly or through a team.
func (a *Accounts) CheckUnbind(ctx context.Context, b identity.RoleBinding) error {
	if b.Role != a.adminRole() {
		return nil
	}
	return a.keepsAdmin(ctx, adminChange{drop: &b})
}

// CheckLeave is ErrLastAdmin when taking userID out of team teamID would leave no enabled person
// holding the administrator role.
func (a *Accounts) CheckLeave(ctx context.Context, teamID, userID string) error {
	return a.keepsAdmin(ctx, adminChange{leave: &identity.TeamMember{TeamID: teamID, UserID: userID}})
}

type selfExpiry struct{}

func (selfExpiry) Error() string {
	return "web: you cannot put an expiry on your own account; ask another administrator"
}

func (selfExpiry) Is(target error) bool { return target == ErrSelf }

func (a *Accounts) checkGone(ctx context.Context, userID string) error {
	return a.checkLeaving(ctx, userID, ErrSelf)
}

func (a *Accounts) checkExpiring(ctx context.Context, userID string) error {
	return a.checkLeaving(ctx, userID, ErrSelfExpiry)
}

func (a *Accounts) checkLeaving(ctx context.Context, userID string, self error) error {
	if p, ok := kernel.PrincipalFrom(ctx); ok && (p.Kind == kernel.User || p.Kind == kernel.Service) && p.ID == userID {
		return self
	}
	return a.keepsAdmin(ctx, adminChange{gone: userID})
}

func (a *Accounts) eligibleAdmin(ctx context.Context, id string, lasting bool) (bool, error) {
	u, err := a.Directory.Get(ctx, id)
	if errors.Is(err, identity.ErrNoUser) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if lasting && u.ExpiresAt != nil {
		return false, nil
	}
	return !u.Disabled && !u.Expired(a.now()) && u.Kind != identity.Service, nil
}

func (a *Accounts) keepsAdmin(ctx context.Context, c adminChange) error {
	if _, err := a.dir(); err != nil {
		return err
	}
	if a.adminRole() == "" {
		return ErrNoAdminRole
	}
	for _, lasting := range []bool{true, false} {
		before, after, err := a.adminHolders(ctx, c, lasting)
		if err != nil {
			return err
		}
		after = slices.DeleteFunc(after, func(id string) bool { return id == c.gone })
		if kept, err := a.anyAdmin(ctx, after, lasting); err != nil || kept {
			return err
		}
		if had, err := a.anyAdmin(ctx, before, lasting); err != nil {
			return err
		} else if had {
			return ErrLastAdmin
		}
	}
	return nil
}

func (a *Accounts) anyAdmin(ctx context.Context, ids []string, lasting bool) (bool, error) {
	for _, id := range ids {
		if ok, err := a.eligibleAdmin(ctx, id, lasting); err != nil || ok {
			return ok, err
		}
	}
	return false, nil
}

func (a *Accounts) adminHolders(ctx context.Context, c adminChange, lasting bool) (before, after []string, err error) {
	add := func(list []string, id string) []string {
		if slices.Contains(list, id) {
			return list
		}
		return append(list, id)
	}
	if a.Stores.Bindings == nil {
		return nil, nil, nil
	}
	bs, err := a.Stores.Bindings.Holders(ctx, a.adminRole())
	if err != nil {
		return nil, nil, err
	}
	for _, b := range bs {
		if !b.Expires.IsZero() && (lasting || !a.now().Before(b.Expires)) {
			continue
		}
		dropped := c.drop != nil && c.drop.SubjectKind == b.SubjectKind && c.drop.SubjectID == b.SubjectID
		switch b.SubjectKind {
		case identity.SubjectUser:
			before = add(before, b.SubjectID)
			if !dropped {
				after = add(after, b.SubjectID)
			}
		case identity.SubjectTeam:
			members, err := a.manualMembers(ctx, b.SubjectID)
			if err != nil {
				return nil, nil, err
			}
			for _, m := range members {
				before = add(before, m.UserID)
				left := c.leave != nil && c.leave.TeamID == b.SubjectID && c.leave.UserID == m.UserID
				if !dropped && !left {
					after = add(after, m.UserID)
				}
			}
		}
	}
	return before, after, nil
}

func (a *Accounts) manualMembers(ctx context.Context, teamID string) ([]identity.TeamMember, error) {
	if a.Stores.Teams == nil {
		return nil, nil
	}
	t, err := a.Stores.Teams.Team(ctx, teamID)
	if errors.Is(err, identity.ErrNoTeam) {
		return nil, nil
	}
	if err != nil || t.Source != identity.TeamManual {
		return nil, err
	}
	return a.Stores.Teams.Members(ctx, teamID)
}
