package web

import (
	"context"
	"errors"
	"time"

	"github.com/tradalab/scorix/auth/identity"
)

const reasonAdminReset = "admin_reset"

// ResetAdmin makes login an enabled administrator with the password pw, no second factor, no
// expiry on the account or its binding and no access token, creating it when missing. Replicas
// starting together reset it one after another.
func (a *Accounts) ResetAdmin(ctx context.Context, login, pw string) (identity.User, bool, error) {
	u, created, err := a.resetAdminOnce(ctx, login, pw)
	if errors.Is(err, identity.ErrLoginTaken) {
		return a.resetAdminOnce(ctx, login, pw)
	}
	return u, created, err
}

func (a *Accounts) resetAdminOnce(ctx context.Context, login, pw string) (u identity.User, created bool, err error) {
	dir, err := a.dir()
	if err != nil {
		return identity.User{}, false, err
	}
	ctx, end := identity.Atomic(ctx)
	defer end(&err)
	err = identity.Serialized(ctx, a.Stores.Serial, "admin-reset", func(ctx context.Context) error {
		u, err = dir.ByLogin(ctx, login)
		if errors.Is(err, identity.ErrNoUser) {
			u, err = a.Create(ctx, identity.User{Login: login}, pw, []string{a.adminRole()})
			created = err == nil
			return err
		}
		if err != nil {
			return err
		}
		u, err = a.resetAdmin(ctx, u, pw)
		return err
	})
	return u, created, err
}

func (a *Accounts) resetAdmin(ctx context.Context, u identity.User, pw string) (identity.User, error) {
	disabled, never := false, time.Time{}
	if _, err := a.Update(ctx, u.ID, UserChange{Disabled: &disabled, ExpiresAt: &never}); err != nil {
		return u, err
	}
	if _, err := a.ResetMFA(ctx, u); err != nil {
		return u, err
	}
	u, err := a.SetPassword(ctx, u, pw, false, "")
	if err != nil {
		return u, err
	}
	if _, err := a.RevokeTokens(ctx, u, reasonAdminReset); err != nil {
		return u, err
	}
	if err := a.ClearThrottle(ctx, u); err != nil {
		return u, err
	}
	return u, a.Bind(ctx, identity.RoleBinding{SubjectKind: identity.SubjectUser, SubjectID: u.ID, Role: a.adminRole()})
}
