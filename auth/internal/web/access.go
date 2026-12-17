package web

import (
	"context"
	"encoding/hex"
	"errors"
	"slices"

	"github.com/tradalab/scorix/auth/identity"
)

// ErrNoTeams is a team or binding change through Accounts with no Stores.Teams or Bindings.
var ErrNoTeams = errors.New("web: this app keeps no teams or role bindings")

func (a *Accounts) teams() (identity.TeamStore, identity.RoleBindingStore, error) {
	if a.Stores.Teams == nil || a.Stores.Bindings == nil {
		return nil, nil, ErrNoTeams
	}
	return a.Stores.Teams, a.Stores.Bindings, nil
}

// CreateTeam makes a manual team named name.
func (a *Accounts) CreateTeam(ctx context.Context, name string) (identity.Team, error) {
	teams, _, err := a.teams()
	if err != nil {
		return identity.Team{}, err
	}
	if err := a.authorize(ctx, ActCreateTeam, Target{Kind: TargetTeam, ID: name}); err != nil {
		return identity.Team{}, err
	}
	t := identity.Team{ID: identity.NewID(), Name: name, Source: identity.TeamManual}
	return t, teams.CreateTeam(ctx, t)
}

// DeleteTeam removes team id and ends its members' sessions; a team whose members are the last
// administrators is ErrLastAdmin.
func (a *Accounts) DeleteTeam(ctx context.Context, id string) (err error) {
	teams, _, err := a.teams()
	if err != nil {
		return err
	}
	if err := a.authorize(ctx, ActDeleteTeam, Target{Kind: TargetTeam, ID: id}); err != nil {
		return err
	}
	ctx, end := identity.Atomic(ctx)
	defer end(&err)
	members, err := teams.Members(ctx, id)
	if err != nil {
		return err
	}
	err = a.AdminChange(ctx, func(ctx context.Context) error {
		if err := a.CheckUnbind(ctx, identity.RoleBinding{SubjectKind: identity.SubjectTeam, SubjectID: id, Role: a.adminRole()}); err != nil {
			return err
		}
		if a.Grants != nil {
			if err := RevokeGrantsOf(ctx, a.Grants, identity.SubjectTeam, id); err != nil {
				return err
			}
		}
		return teams.DeleteTeam(ctx, id)
	})
	if err != nil {
		return err
	}
	a.emit(ctx, identity.EventTeamDeleted, "", map[string]any{"team": id})
	ids := make([]string, 0, len(members))
	for _, m := range members {
		ids = append(ids, m.UserID)
	}
	return a.restampUsers(ctx, ids)
}

// AddMember puts userID in team teamID by hand.
func (a *Accounts) AddMember(ctx context.Context, teamID, userID string) error {
	teams, _, err := a.teams()
	if err != nil {
		return err
	}
	if err := a.authorize(ctx, ActAddMember, Target{Kind: TargetTeam, ID: teamID, Member: userID}); err != nil {
		return err
	}
	if err := teams.AddMember(ctx, teamID, userID, identity.TeamManual); err != nil {
		return err
	}
	a.changed(ctx)
	return nil
}

// RemoveMember takes userID out of team teamID and ends their sessions; taking out the last
// administrator is ErrLastAdmin.
func (a *Accounts) RemoveMember(ctx context.Context, teamID, userID string) (err error) {
	teams, _, err := a.teams()
	if err != nil {
		return err
	}
	if err := a.authorize(ctx, ActRemoveMember, Target{Kind: TargetTeam, ID: teamID, Member: userID}); err != nil {
		return err
	}
	ctx, end := identity.Atomic(ctx)
	defer end(&err)
	err = a.AdminChange(ctx, func(ctx context.Context) error {
		if err := a.CheckLeave(ctx, teamID, userID); err != nil {
			return err
		}
		return teams.RemoveMember(ctx, teamID, userID)
	})
	if err != nil {
		return err
	}
	return a.restampUsers(ctx, []string{userID})
}

// Bind gives b; a binding of the administrator role with Expires on its last holder is
// ErrLastAdmin.
func (a *Accounts) Bind(ctx context.Context, b identity.RoleBinding) (err error) {
	_, bindings, err := a.teams()
	if err != nil {
		return err
	}
	if err := a.authorize(ctx, ActBind, Target{Kind: TargetBinding, Subject: b.SubjectKind, ID: b.SubjectID, Roles: []string{b.Role}}); err != nil {
		return err
	}
	ctx, end := identity.Atomic(ctx)
	defer end(&err)
	err = a.AdminChange(ctx, func(ctx context.Context) error {
		if !b.Expires.IsZero() {
			if err := a.CheckUnbind(ctx, b); err != nil {
				return err
			}
		}
		return bindings.Bind(ctx, b)
	})
	if err == nil {
		a.changed(ctx)
	}
	return err
}

// Unbind revokes b and ends the sessions of whom it reached, or does nothing when nobody holds
// it; revoking the last administrator's binding is ErrLastAdmin.
func (a *Accounts) Unbind(ctx context.Context, b identity.RoleBinding) (err error) {
	_, bindings, err := a.teams()
	if err != nil {
		return err
	}
	if err := a.authorize(ctx, ActUnbind, Target{Kind: TargetBinding, Subject: b.SubjectKind, ID: b.SubjectID, Roles: []string{b.Role}}); err != nil {
		return err
	}
	ctx, end := identity.Atomic(ctx)
	defer end(&err)
	held := false
	err = a.AdminChange(ctx, func(ctx context.Context) error {
		if err := a.CheckUnbind(ctx, b); err != nil {
			return err
		}
		now, err := bindings.Bindings(ctx, b.SubjectKind, b.SubjectID)
		if err != nil {
			return err
		}
		held = slices.ContainsFunc(now, func(h identity.RoleBinding) bool { return h.Role == b.Role })
		return bindings.Unbind(ctx, b)
	})
	if err != nil || !held {
		return err
	}
	return a.RestampSubject(ctx, b.SubjectKind, b.SubjectID)
}

// Link ties the sign-in source subject to u, or unties it when unlink; a subject tied to another
// user is identity.ErrSourceTaken, and tying one to a service account is ErrServiceAccount.
func (a *Accounts) Link(ctx context.Context, u identity.User, source, subject string, unlink bool) error {
	dir, err := a.dir()
	if err != nil {
		return err
	}
	act := ActLink
	if unlink {
		act = ActUnlink
	}
	if err := a.authorize(ctx, act, UserTarget(u.ID)); err != nil {
		return err
	}
	if !unlink && u.Kind == identity.Service {
		return ErrServiceAccount
	}
	if !unlink {
		return dir.Link(ctx, u.ID, source, subject)
	}
	if owner, err := dir.BySource(ctx, source, subject); err == nil && owner.ID != u.ID {
		return identity.ErrSourceTaken
	}
	return dir.Unlink(ctx, source, subject)
}

// Unblock lifts the tombstone of the sign-in source subject, so it may make an account again.
func (a *Accounts) Unblock(ctx context.Context, source, subject string) error {
	dir, err := a.dir()
	if err != nil {
		return err
	}
	if err := a.authorize(ctx, ActUnblock, Target{Kind: TargetBlocked, ID: subject, Source: source}); err != nil {
		return err
	}
	return dir.LiftTombstone(ctx, source, subject)
}

// RevokeInvite drops the live invite whose id is the hex SHA-256 of its token.
func (a *Accounts) RevokeInvite(ctx context.Context, id string) error {
	dir, err := a.dir()
	if err != nil {
		return err
	}
	if err := a.authorize(ctx, ActRevokeInvite, Target{Kind: TargetInvite, ID: id}); err != nil {
		return err
	}
	raw, err := hex.DecodeString(id)
	if err != nil || len(raw) != 32 {
		return identity.ErrNoInvite
	}
	return dir.DropInvite(ctx, [32]byte(raw))
}
