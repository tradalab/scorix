package web

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/tradalab/scorix/auth/identity"
)

const (
	reasonExpired   = "expired"
	reasonDormant   = "dormant"
	reasonOwnerGone = "owner_gone"
	lifecyclePage   = 500
)

// DisableInactive disables every user past ExpiresAt and, with dormant above 0, every person
// whose last sign-in and token use are older (NIST AC-2(2), AC-2(3)) but the last administrator.
// Each gets a new stamp and user.disabled with its reason; it returns how many.
func (a *Accounts) DisableInactive(ctx context.Context, dormant time.Duration) (int, error) {
	dir, err := a.dir()
	if err != nil {
		return 0, err
	}
	now := a.now()
	type due struct {
		u      identity.User
		reason string
	}
	var found []due
	enabled := false
	q := identity.UserQuery{Disabled: &enabled, Limit: lifecyclePage}
	for {
		list, next, err := dir.List(ctx, q)
		if err != nil {
			return 0, err
		}
		for _, u := range list {
			switch {
			case u.Expired(now):
				found = append(found, due{u, reasonExpired})
			case u.Kind == identity.Service && u.Owner != "":
				orphan, err := a.ownerGone(ctx, dir, u)
				if err != nil {
					return 0, err
				}
				if orphan {
					found = append(found, due{u, reasonOwnerGone})
				}
			case dormant > 0 && u.Kind != identity.Service && now.Sub(u.Idle()) > dormant:
				used, err := a.lastTokenUse(ctx, u.ID)
				if err != nil {
					return 0, err
				}
				if now.Sub(used) > dormant {
					found = append(found, due{u, reasonDormant})
				}
			}
		}
		if next == "" {
			break
		}
		q.Cursor = next
	}
	n := 0
	for _, d := range found {
		due := identity.Inactive{Now: now, Expired: d.reason != reasonDormant, IdleBefore: now.Add(-dormant)}
		disabled, err := a.disableOne(ctx, d.u, d.reason, due)
		if errors.Is(err, ErrLastAdmin) || errors.Is(err, identity.ErrNoUser) {
			continue
		}
		if err != nil {
			return n, err
		}
		if disabled {
			n++
		}
	}
	if n > 0 {
		a.changed(ctx)
	}
	return n, nil
}

func (a *Accounts) ownerGone(ctx context.Context, dir identity.UserStore, u identity.User) (bool, error) {
	_, err := dir.Get(ctx, u.Owner)
	if errors.Is(err, identity.ErrNoUser) {
		return true, nil
	}
	return false, err
}

func (a *Accounts) disableOne(ctx context.Context, u identity.User, reason string, due identity.Inactive) (disabled bool, err error) {
	if err := a.authorize(ctx, ActDisableUser, UserTarget(u.ID)); err != nil {
		return false, err
	}
	ctx, end := identity.Atomic(ctx)
	defer end(&err)
	err = a.AdminChange(ctx, func(ctx context.Context) error {
		if reason == reasonDormant {
			if err := a.keepsAdmin(ctx, adminChange{gone: u.ID}); err != nil {
				return err
			}
		}
		var err error
		disabled, err = a.disableDue(ctx, u.ID, reason, due)
		return err
	})
	if err != nil || !disabled {
		return false, err
	}
	if reason == reasonOwnerGone {
		a.emit(ctx, identity.EventUserUpdated, u.ID, map[string]any{"reason": reason, "expires": due.Now})
	}
	a.emit(ctx, identity.EventUserDisabled, u.ID, map[string]any{"reason": reason})
	return true, nil
}

var errNotDue = errors.New("web: the account is not due for disabling any more")

func (a *Accounts) disableDue(ctx context.Context, id, reason string, due identity.Inactive) (bool, error) {
	_, err := a.restamp(ctx, id, "", func(u *identity.User) error {
		if reason == reasonOwnerGone && !u.Disabled && !u.Expired(due.Now) {
			u.ExpiresAt = &due.Now
		}
		if !due.Holds(*u) {
			return errNotDue
		}
		u.Disabled = true
		return nil
	})
	if errors.Is(err, errNotDue) || errors.Is(err, identity.ErrNoUser) {
		return false, nil
	}
	return err == nil, err
}

func (a *Accounts) lastTokenUse(ctx context.Context, userID string) (time.Time, error) {
	var last time.Time
	if a.Stores.Tokens == nil {
		return last, nil
	}
	tokens, err := a.Stores.Tokens.Tokens(ctx, userID)
	if err != nil {
		return last, err
	}
	for _, t := range tokens {
		if t.LastUsed.After(last) {
			last = t.LastUsed
		}
	}
	return last, nil
}

// RevokeTokens deletes every access token of u and, when there were any, emits
// credential.changed with credential "token", change "revoke" and reason. It returns how many.
func (a *Accounts) RevokeTokens(ctx context.Context, u identity.User, reason string) (n int, err error) {
	if a.Stores.Tokens == nil {
		return 0, nil
	}
	if err := a.authorize(ctx, ActRevokeTokens, UserTarget(u.ID)); err != nil {
		return 0, err
	}
	ctx, end := identity.Atomic(ctx)
	defer end(&err)
	n, err = a.Stores.Tokens.DeleteTokens(ctx, u.ID)
	if err != nil || n == 0 {
		return n, err
	}
	a.emit(ctx, identity.EventCredentialChanged, u.ID, map[string]any{"credential": "token", "change": "revoke", "reason": reason, "count": n})
	return n, nil
}

// RevokeToken deletes u's access token whose hash is hash and emits credential.changed as
// RevokeTokens does; a token u does not own is identity.ErrNoToken.
func (a *Accounts) RevokeToken(ctx context.Context, u identity.User, hash [32]byte, reason string) (err error) {
	if a.Stores.Tokens == nil {
		return identity.ErrNoToken
	}
	if err := a.authorize(ctx, ActRevokeTokens, UserTarget(u.ID)); err != nil {
		return err
	}
	ctx, end := identity.Atomic(ctx)
	defer end(&err)
	t, err := a.Stores.Tokens.Token(ctx, hash)
	if err != nil {
		return err
	}
	if t.UserID != u.ID {
		return identity.ErrNoToken
	}
	if err := a.Stores.Tokens.DeleteToken(ctx, hash); err != nil {
		return err
	}
	a.emit(ctx, identity.EventCredentialChanged, u.ID, map[string]any{"credential": "token", "change": "revoke", "reason": reason, "count": 1})
	return nil
}

// ResetMFA removes u's second factors, recovery codes and passkeys, gives u a new stamp so
// every session ends, and tells u. A password set under the second-factor minimum must change.
func (a *Accounts) ResetMFA(ctx context.Context, u identity.User) (_ identity.User, err error) {
	if _, err := a.dir(); err != nil {
		return identity.User{}, err
	}
	if err := a.authorize(ctx, ActResetMFA, UserTarget(u.ID)); err != nil {
		return identity.User{}, err
	}
	ctx, end := identity.Atomic(ctx)
	defer end(&err)
	if a.Stores.MFA != nil {
		if err := a.Stores.MFA.DeleteFactors(ctx, u.ID); err != nil {
			return identity.User{}, err
		}
	}
	if a.Stores.Passkeys != nil {
		if _, err := a.Stores.Passkeys.DeleteAll(ctx, u.ID); err != nil {
			return identity.User{}, err
		}
	}
	u, err = a.restampFactors(ctx, u.ID, "")
	if err != nil {
		return identity.User{}, err
	}
	a.emit(ctx, identity.EventCredentialChanged, u.ID, map[string]any{"credential": "mfa", "reason": "admin"})
	a.notify(ctx, u, ChangedMFA)
	return u, nil
}

// ClearThrottle forgets the failed password, sign-in link, reset link and second factor
// attempts counted against u, so u may try again at once.
func (a *Accounts) ClearThrottle(ctx context.Context, u identity.User) error {
	dir, err := a.dir()
	if err != nil {
		return err
	}
	if err := a.authorize(ctx, ActClearThrottle, UserTarget(u.ID)); err != nil {
		return err
	}
	keys := []string{identity.AccountKey(u.Login), identity.MFAKey(u.ID)}
	for _, name := range []string{u.Login, u.Email} {
		if name = strings.ToLower(name); name != "" {
			keys = append(keys, identity.AccountKey(magicAccountKey+name), identity.AccountKey(resetAccountKey+name))
		}
	}
	for _, k := range keys {
		if err := dir.Clear(ctx, k); err != nil {
			return err
		}
	}
	return nil
}

// Profile is what a user edits of their own account; a nil field stays as it is.
type Profile struct {
	Name, Email, Locale, ZoneInfo *string
}

func trimmed(v *string) *string {
	if v == nil {
		return nil
	}
	s := strings.TrimSpace(*v)
	return &s
}

// UpdateProfile applies p to user userID. Locale must be a BCP 47 tag and ZoneInfo an IANA zone;
// a new Email is not verified and the old address is told. An account from an OpenID Provider
// is ErrProfileManaged, as its provider's claims win at each sign-in.
func (a *Accounts) UpdateProfile(ctx context.Context, userID string, p Profile) (identity.User, error) {
	dir, err := a.dir()
	if err != nil {
		return identity.User{}, err
	}
	u, err := dir.Get(ctx, userID)
	if err != nil {
		return identity.User{}, err
	}
	if ctx, err = a.Authorize(ctx, ActOwn, UserTarget(userID)); err != nil {
		return identity.User{}, err
	}
	if strings.HasPrefix(u.Source, oidcSource) {
		return identity.User{}, ErrProfileManaged
	}
	change := UserChange{Name: trimmed(p.Name), Email: trimmed(p.Email), ZoneInfo: trimmed(p.ZoneInfo)}
	if p.Locale != nil {
		tag, err := identity.NormalizeLocale(strings.TrimSpace(*p.Locale))
		if err != nil {
			return identity.User{}, err
		}
		change.Locale = &tag
	}
	if change.ZoneInfo != nil {
		if err := identity.CheckZone(*change.ZoneInfo); err != nil {
			return identity.User{}, err
		}
	}
	old := u
	if change.against(old, nil).empty() {
		return u, nil
	}
	if u, err = a.update(ctx, userID, change, ActOwn); err != nil {
		return identity.User{}, err
	}
	if old.Email != "" && old.Email != u.Email {
		a.notify(ctx, old, ChangedEmail)
	}
	return u, nil
}
