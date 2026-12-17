package sqlstore

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jmoiron/sqlx"

	"github.com/tradalab/scorix/auth/identity"
)

// Users is an identity.UserStore, CredentialStore and InviteStore on db, run through Migrate first.
type Users struct {
	DB *sqlx.DB

	holdsOnce sync.Once
	holds     chan struct{}
}

// NewUsers is Users on db.
func NewUsers(db *sqlx.DB) *Users { return &Users{DB: db} }

var (
	_ identity.UserStore         = (*Users)(nil)
	_ identity.SourceLister      = (*Users)(nil)
	_ identity.ClaimRoleRecorder = (*Users)(nil)
	_ identity.CredentialStore   = (*Users)(nil)
	_ identity.InviteStore       = (*Users)(nil)
	_ identity.AccountStore      = (*Users)(nil)
	_ identity.PasswordRehasher  = (*Users)(nil)
)

const userColumns = `id, login, name, email, kind, disabled, must_change, source, stamp, attributes, created, updated,
 email_verified, locale, zoneinfo, last_signin, expires_at, must_change_since, short_password, owner_id, pending, claim_roles`

func (s *Users) exec(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return onDB(ctx, s.DB).ExecContext(ctx, s.DB.Rebind(query), args...)
}

func userArgs(u identity.User) ([]any, error) {
	attrs, err := json.Marshal(u.Attributes)
	if err != nil {
		return nil, fmt.Errorf("sqlstore: user attributes: %w", err)
	}
	return []any{u.ID, u.Login, u.Name, u.Email, string(u.Kind), u.Disabled, u.MustChange, u.Source, u.Stamp,
		string(attrs), micro(u.Created), micro(u.Updated), u.EmailVerified, u.Locale, u.ZoneInfo, usedMicro(u.LastSignIn), expiresMicro(u.ExpiresAt), usedMicro(u.MustChangeSince),
		u.ShortPassword, u.Owner, u.Pending}, nil
}

func claimRolesArg(roles []string) (any, error) {
	if roles == nil {
		return nil, nil
	}
	b, err := json.Marshal(roles)
	if err != nil {
		return nil, fmt.Errorf("sqlstore: claim roles: %w", err)
	}
	return string(b), nil
}

func expiresMicro(t *time.Time) int64 {
	if t == nil {
		return 0
	}
	return micro(*t)
}

func scanUser(r row) (identity.User, error) {
	var (
		u                   identity.User
		kind, attrs         string
		created, updated    int64
		lastSignIn, expires int64
		mustChangeSince     int64
		claimRoles          sql.NullString
	)
	if err := r.Scan(&u.ID, &u.Login, &u.Name, &u.Email, &kind, &u.Disabled, &u.MustChange, &u.Source, &u.Stamp,
		&attrs, &created, &updated, &u.EmailVerified, &u.Locale, &u.ZoneInfo, &lastSignIn, &expires, &mustChangeSince,
		&u.ShortPassword, &u.Owner, &u.Pending, &claimRoles); err != nil {
		return identity.User{}, err
	}
	if claimRoles.Valid {
		u.ClaimRoles = []string{}
		if err := json.Unmarshal([]byte(claimRoles.String), &u.ClaimRoles); err != nil {
			return identity.User{}, fmt.Errorf("sqlstore: claim roles: %w", err)
		}
	}
	if err := json.Unmarshal([]byte(attrs), &u.Attributes); err != nil {
		return identity.User{}, fmt.Errorf("sqlstore: user attributes: %w", err)
	}
	u.Kind = identity.Kind(kind)
	u.Created, u.Updated = fromMicro(created), fromMicro(updated)
	if lastSignIn != 0 {
		u.LastSignIn = fromMicro(lastSignIn)
	}
	u.MustChangeSince = fromMicro(mustChangeSince)
	if expires != 0 {
		at := fromMicro(expires)
		u.ExpiresAt = &at
	}
	return u, nil
}

func (s *Users) one(ctx context.Context, where string, args ...any) (identity.User, error) {
	return oneUser(ctx, onDB(ctx, s.DB), where, args...)
}

func oneUser(ctx context.Context, q querier, where string, args ...any) (identity.User, error) {
	rows, err := q.QueryContext(ctx, q.Rebind(`SELECT `+userColumns+` FROM scorix_user WHERE `+where), args...)
	if err != nil {
		return identity.User{}, fmt.Errorf("sqlstore: get user: %w", err)
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return identity.User{}, fmt.Errorf("sqlstore: get user: %w", err)
		}
		return identity.User{}, identity.ErrNoUser
	}
	u, err := scanUser(rows)
	if err != nil {
		return identity.User{}, fmt.Errorf("sqlstore: get user: %w", err)
	}
	return u, nil
}

func (s *Users) Create(ctx context.Context, u identity.User) error {
	args, err := userArgs(u)
	if err != nil {
		return err
	}
	roles, err := claimRolesArg(u.ClaimRoles)
	if err != nil {
		return err
	}
	res, err := s.exec(ctx, `INSERT INTO scorix_user (`+userColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (login) DO NOTHING`, append(args, roles)...)
	if err != nil {
		return fmt.Errorf("sqlstore: create user: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("sqlstore: create user: %w", err)
	} else if n == 0 {
		return identity.ErrLoginTaken
	}
	return nil
}

func (s *Users) Get(ctx context.Context, id string) (identity.User, error) {
	return s.one(ctx, `id = ?`, id)
}

func (s *Users) ByLogin(ctx context.Context, login string) (identity.User, error) {
	return s.one(ctx, `login = ?`, login)
}

func (s *Users) BySource(ctx context.Context, source, subject string) (identity.User, error) {
	return s.one(ctx, `id = (SELECT user_id FROM scorix_user_source WHERE source = ? AND subject = ?)`, source, subject)
}

func (s *Users) Link(ctx context.Context, userID, source, subject string) error {
	res, err := s.exec(ctx, `INSERT INTO scorix_user_source (user_id, source, subject)
SELECT ?, ?, ? WHERE EXISTS (SELECT 1 FROM scorix_user WHERE id = ?)
ON CONFLICT (source, subject) DO NOTHING`, userID, source, subject, userID)
	if err != nil {
		return fmt.Errorf("sqlstore: link user: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("sqlstore: link user: %w", err)
	} else if n == 1 {
		return nil
	}
	var owner string
	err = onDB(ctx, s.DB).QueryRowContext(ctx, s.DB.Rebind(`SELECT user_id FROM scorix_user_source WHERE source = ? AND subject = ?`), source, subject).Scan(&owner)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return identity.ErrNoUser
	case err != nil:
		return fmt.Errorf("sqlstore: link user: %w", err)
	case owner != userID:
		return identity.ErrSourceTaken
	}
	return nil
}

func (s *Users) Sources(ctx context.Context, userID string) ([]string, error) {
	out := []string{}
	if err := onDB(ctx, s.DB).SelectContext(ctx, &out, s.DB.Rebind(`SELECT DISTINCT source FROM scorix_user_source WHERE user_id = ? ORDER BY source`), userID); err != nil {
		return nil, fmt.Errorf("sqlstore: sources of user: %w", err)
	}
	return out, nil
}

func (s *Users) Unlink(ctx context.Context, source, subject string) error {
	if _, err := s.exec(ctx, `DELETE FROM scorix_user_source WHERE source = ? AND subject = ?`, source, subject); err != nil {
		return fmt.Errorf("sqlstore: unlink user: %w", err)
	}
	return nil
}

// Edit reads user id under a row lock, or on SQLite inside the write lock, held until the unit of
// work ctx carries ends.
func (s *Users) Edit(ctx context.Context, id string, change func(*identity.User) error) (identity.User, error) {
	tx, commit, rollback, err := begin(ctx, s.DB)
	if err != nil {
		return identity.User{}, fmt.Errorf("sqlstore: edit user: %w", err)
	}
	defer func() { _ = rollback() }()
	u, err := s.locked(ctx, tx, id)
	if err != nil {
		return identity.User{}, err
	}
	if err := change(&u); err != nil {
		return identity.User{}, err
	}
	u.ID = id
	if err := updateUser(ctx, tx, u); err != nil {
		return identity.User{}, err
	}
	if u, err = oneUser(ctx, tx, `id = ?`, id); err != nil {
		return identity.User{}, err
	}
	if err := commit(); err != nil {
		return identity.User{}, fmt.Errorf("sqlstore: edit user: %w", err)
	}
	return u, nil
}

func (s *Users) locked(ctx context.Context, tx *sqlx.Tx, id string) (identity.User, error) {
	if s.postgres() {
		return oneUser(ctx, tx, `id = ? FOR UPDATE`, id)
	}
	if _, err := tx.ExecContext(ctx, tx.Rebind(`UPDATE scorix_user SET id = id WHERE id = ?`), id); err != nil {
		return identity.User{}, fmt.Errorf("sqlstore: lock user: %w", err)
	}
	return oneUser(ctx, tx, `id = ?`, id)
}

func (s *Users) Update(ctx context.Context, u identity.User) error {
	return updateUser(ctx, onDB(ctx, s.DB), u)
}

func updateUser(ctx context.Context, q querier, u identity.User) error {
	args, err := userArgs(u)
	if err != nil {
		return err
	}
	args = append(append(args[1:15:15], args[16:]...), u.ID, u.Login, u.ID)
	res, err := q.ExecContext(ctx, q.Rebind(`UPDATE scorix_user SET login = ?, name = ?, email = ?, kind = ?, disabled = ?, must_change = ?,
 source = ?, stamp = ?, attributes = ?, created = ?, updated = ?, email_verified = ?, locale = ?, zoneinfo = ?, expires_at = ?,
 must_change_since = ?, short_password = ?, owner_id = ?, pending = ?
WHERE id = ? AND NOT EXISTS (SELECT 1 FROM scorix_user other WHERE other.login = ? AND other.id <> ?)`), args...)
	if err != nil {
		return fmt.Errorf("sqlstore: update user: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("sqlstore: update user: %w", err)
	} else if n == 1 {
		return nil
	}
	if _, err := oneUser(ctx, q, `id = ?`, u.ID); err != nil {
		return err
	}
	return identity.ErrLoginTaken
}

// SetClaimRoles records the roles userID's last sign-in mapped to; an unknown user is identity.ErrNoUser.
func (s *Users) SetClaimRoles(ctx context.Context, userID string, roles []string) error {
	arg, err := claimRolesArg(roles)
	if err != nil {
		return err
	}
	res, err := s.exec(ctx, `UPDATE scorix_user SET claim_roles = ? WHERE id = ?`, arg, userID)
	if err != nil {
		return fmt.Errorf("sqlstore: set claim roles: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("sqlstore: set claim roles: %w", err)
	} else if n == 0 {
		return identity.ErrNoUser
	}
	return nil
}

func (s *Users) SetLastSignIn(ctx context.Context, userID string, at time.Time) error {
	res, err := s.exec(ctx, `UPDATE scorix_user SET last_signin = ? WHERE id = ?`, micro(at), userID)
	if err != nil {
		return fmt.Errorf("sqlstore: set last sign-in: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("sqlstore: set last sign-in: %w", err)
	} else if n == 0 {
		return identity.ErrNoUser
	}
	return nil
}

func (s *Users) List(ctx context.Context, q identity.UserQuery) ([]identity.User, string, error) {
	after, err := q.After()
	if err != nil {
		return nil, "", err
	}
	limit := q.PageLimit()
	var (
		where = []string{`login > ?`}
		args  = []any{after}
	)
	if q.Disabled != nil {
		where = append(where, `disabled = ?`)
		args = append(args, *q.Disabled)
	}
	if q.Prefix != "" {
		n := utf8.RuneCountInString(q.Prefix)
		where = append(where, `(substr(login, 1, ?) = ? OR substr(email, 1, ?) = ?)`)
		args = append(args, n, q.Prefix, n, q.Prefix)
	}
	args = append(args, limit+1)
	rows, err := onDB(ctx, s.DB).QueryContext(ctx, s.DB.Rebind(`SELECT `+userColumns+` FROM scorix_user WHERE `+
		strings.Join(where, ` AND `)+` ORDER BY login LIMIT ?`), args...)
	if err != nil {
		return nil, "", fmt.Errorf("sqlstore: list users: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []identity.User{}
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, "", fmt.Errorf("sqlstore: list users: %w", err)
		}
		out = append(out, u)
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("sqlstore: list users: %w", err)
	}
	if len(out) <= limit {
		return out, "", nil
	}
	out = out[:limit]
	return out, identity.CursorAfter(out[limit-1].Login), nil
}

func (s *Users) Delete(ctx context.Context, id string) error {
	tx, commit, rollback, err := begin(ctx, s.DB)
	if err != nil {
		return fmt.Errorf("sqlstore: delete user: %w", err)
	}
	defer func() { _ = rollback() }()
	if _, err := tx.ExecContext(ctx, tx.Rebind(`INSERT INTO scorix_user_tombstone (source, subject, user_id, login, deleted)
SELECT s.source, s.subject, s.user_id, u.login, ? FROM scorix_user_source s JOIN scorix_user u ON u.id = s.user_id WHERE s.user_id = ?
ON CONFLICT (source, subject) DO UPDATE SET user_id = excluded.user_id, login = excluded.login, deleted = excluded.deleted`), micro(time.Now()), id); err != nil {
		return fmt.Errorf("sqlstore: delete user: %w", err)
	}
	for _, q := range []string{`DELETE FROM scorix_user_source WHERE user_id = ?`, `DELETE FROM scorix_password WHERE user_id = ?`,
		`DELETE FROM scorix_password_reset WHERE user_id = ?`} {
		if _, err := tx.ExecContext(ctx, tx.Rebind(q), id); err != nil {
			return fmt.Errorf("sqlstore: delete user: %w", err)
		}
	}
	res, err := tx.ExecContext(ctx, tx.Rebind(`DELETE FROM scorix_user WHERE id = ?`), id)
	if err != nil {
		return fmt.Errorf("sqlstore: delete user: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("sqlstore: delete user: %w", err)
	} else if n == 0 {
		return identity.ErrNoUser
	}
	if err := commit(); err != nil {
		return fmt.Errorf("sqlstore: delete user: %w", err)
	}
	return nil
}

func (s *Users) Tombstone(ctx context.Context, source, subject string) (identity.Tombstone, error) {
	t := identity.Tombstone{Source: source, Subject: subject}
	var deleted int64
	err := onDB(ctx, s.DB).QueryRowContext(ctx, s.DB.Rebind(`SELECT user_id, login, deleted FROM scorix_user_tombstone WHERE source = ? AND subject = ?`), source, subject).
		Scan(&t.UserID, &t.Login, &deleted)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return identity.Tombstone{}, identity.ErrNoTombstone
	case err != nil:
		return identity.Tombstone{}, fmt.Errorf("sqlstore: get tombstone: %w", err)
	}
	t.Deleted = fromMicro(deleted)
	return t, nil
}

func (s *Users) Tombstones(ctx context.Context) ([]identity.Tombstone, error) {
	var rows []struct {
		Source  string `db:"source"`
		Subject string `db:"subject"`
		UserID  string `db:"user_id"`
		Login   string `db:"login"`
		Deleted int64  `db:"deleted"`
	}
	if err := onDB(ctx, s.DB).SelectContext(ctx, &rows, `SELECT source, subject, user_id, login, deleted FROM scorix_user_tombstone`); err != nil {
		return nil, fmt.Errorf("sqlstore: list tombstones: %w", err)
	}
	out := make([]identity.Tombstone, 0, len(rows))
	for _, r := range rows {
		out = append(out, identity.Tombstone{Source: r.Source, Subject: r.Subject, UserID: r.UserID, Login: r.Login, Deleted: fromMicro(r.Deleted)})
	}
	slices.SortFunc(out, func(a, b identity.Tombstone) int {
		if c := strings.Compare(a.Source, b.Source); c != 0 {
			return c
		}
		return strings.Compare(a.Subject, b.Subject)
	})
	return out, nil
}

func (s *Users) LiftTombstone(ctx context.Context, source, subject string) error {
	res, err := s.exec(ctx, `DELETE FROM scorix_user_tombstone WHERE source = ? AND subject = ?`, source, subject)
	if err != nil {
		return fmt.Errorf("sqlstore: lift tombstone: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("sqlstore: lift tombstone: %w", err)
	} else if n == 0 {
		return identity.ErrNoTombstone
	}
	return nil
}

func (s *Users) Count(ctx context.Context) (int, error) {
	var n int
	if err := onDB(ctx, s.DB).QueryRowContext(ctx, `SELECT COUNT(*) FROM scorix_user`).Scan(&n); err != nil {
		return 0, fmt.Errorf("sqlstore: count users: %w", err)
	}
	return n, nil
}

func (s *Users) Password(ctx context.Context, userID string) (string, error) {
	var phc string
	err := onDB(ctx, s.DB).QueryRowContext(ctx, s.DB.Rebind(`SELECT phc FROM scorix_password WHERE user_id = ?`), userID).Scan(&phc)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "", identity.ErrNoPassword
	case err != nil:
		return "", fmt.Errorf("sqlstore: get password: %w", err)
	}
	return phc, nil
}

func (s *Users) SetPassword(ctx context.Context, userID, phc string) error {
	res, err := s.exec(ctx, `INSERT INTO scorix_password (user_id, phc, updated)
SELECT ?, ?, ? WHERE EXISTS (SELECT 1 FROM scorix_user WHERE id = ?)
ON CONFLICT (user_id) DO UPDATE SET phc = excluded.phc, updated = excluded.updated`, userID, phc, micro(time.Now()), userID)
	if err != nil {
		return fmt.Errorf("sqlstore: set password: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("sqlstore: set password: %w", err)
	} else if n == 0 {
		return identity.ErrNoUser
	}
	return nil
}

func (s *Users) RehashPassword(ctx context.Context, userID, old, phc string) (bool, error) {
	res, err := s.exec(ctx, `UPDATE scorix_password SET phc = ?, updated = ? WHERE user_id = ? AND phc = ?`, phc, micro(time.Now()), userID, old)
	if err != nil {
		return false, fmt.Errorf("sqlstore: re-hash password: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("sqlstore: re-hash password: %w", err)
	}
	return n == 1, nil
}

func (s *Users) Throttle(ctx context.Context, key string) (identity.Throttle, error) {
	var (
		th          identity.Throttle
		first, last int64
	)
	err := onDB(ctx, s.DB).QueryRowContext(ctx, s.DB.Rebind(`SELECT fails, first_at, last_at FROM scorix_throttle WHERE key = ?`), key).Scan(&th.Fails, &first, &last)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return identity.Throttle{}, nil
	case err != nil:
		return identity.Throttle{}, fmt.Errorf("sqlstore: get throttle: %w", err)
	}
	th.First, th.Last = fromMicro(first), fromMicro(last)
	return th, nil
}

func (s *Users) Fail(ctx context.Context, key string, at time.Time) error {
	_, err := s.exec(ctx, `INSERT INTO scorix_throttle (key, fails, first_at, last_at) VALUES (?, 1, ?, ?)
ON CONFLICT (key) DO UPDATE SET fails = scorix_throttle.fails + 1, last_at = excluded.last_at`, key, micro(at), micro(at))
	if err != nil {
		return fmt.Errorf("sqlstore: record failure: %w", err)
	}
	return nil
}

func (s *Users) Clear(ctx context.Context, key string) error {
	if _, err := s.exec(ctx, `DELETE FROM scorix_throttle WHERE key = ?`, key); err != nil {
		return fmt.Errorf("sqlstore: clear throttle: %w", err)
	}
	return nil
}

func (s *Users) PutInvite(ctx context.Context, inv identity.Invite) error {
	roles := inv.Roles
	if roles == nil {
		roles = []string{}
	}
	rolesJSON, err := json.Marshal(roles)
	if err != nil {
		return err
	}
	_, err = s.exec(ctx, `INSERT INTO scorix_invite (token_hash, login, roles, expires, used) VALUES (?, ?, ?, ?, ?)
ON CONFLICT (token_hash) DO UPDATE SET login = excluded.login, roles = excluded.roles, expires = excluded.expires, used = excluded.used`,
		inv.TokenHash[:], inv.Login, string(rolesJSON), micro(inv.Expires), usedMicro(inv.Used))
	if err != nil {
		return fmt.Errorf("sqlstore: put invite: %w", err)
	}
	return nil
}

func usedMicro(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return micro(t)
}

func (s *Users) ConsumeInvite(ctx context.Context, tokenHash [32]byte, now time.Time) (identity.Invite, error) {
	var (
		inv     = identity.Invite{TokenHash: tokenHash, Used: now}
		roles   string
		expires int64
	)
	err := onDB(ctx, s.DB).QueryRowContext(ctx, s.DB.Rebind(`UPDATE scorix_invite SET used = ?
WHERE token_hash = ? AND used = 0 AND expires > ? RETURNING login, roles, expires`), micro(now), tokenHash[:], micro(now)).
		Scan(&inv.Login, &roles, &expires)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return identity.Invite{}, identity.ErrNoInvite
	case err != nil:
		return identity.Invite{}, fmt.Errorf("sqlstore: consume invite: %w", err)
	}
	if err := json.Unmarshal([]byte(roles), &inv.Roles); err != nil {
		return identity.Invite{}, fmt.Errorf("sqlstore: invite roles: %w", err)
	}
	inv.Expires = fromMicro(expires)
	return inv, nil
}

func (s *Users) SweepInvites(ctx context.Context, now time.Time) (int, error) {
	res, err := s.exec(ctx, `DELETE FROM scorix_invite WHERE used <> 0 OR expires <= ?`, micro(now))
	if err != nil {
		return 0, fmt.Errorf("sqlstore: sweep invites: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("sqlstore: sweep invites: %w", err)
	}
	return int(n), nil
}

func (s *Users) Invites(ctx context.Context, now time.Time) ([]identity.Invite, error) {
	var rows []struct {
		Hash    []byte `db:"token_hash"`
		Login   string `db:"login"`
		Roles   string `db:"roles"`
		Expires int64  `db:"expires"`
	}
	if err := onDB(ctx, s.DB).SelectContext(ctx, &rows, s.DB.Rebind(`SELECT token_hash, login, roles, expires FROM scorix_invite
WHERE used = 0 AND expires > ?`), micro(now)); err != nil {
		return nil, fmt.Errorf("sqlstore: list invites: %w", err)
	}
	out := make([]identity.Invite, 0, len(rows))
	for _, r := range rows {
		if len(r.Hash) != 32 {
			return nil, fmt.Errorf("sqlstore: list invites: a token hash of %d bytes", len(r.Hash))
		}
		inv := identity.Invite{TokenHash: [32]byte(r.Hash), Login: r.Login, Expires: fromMicro(r.Expires)}
		if err := json.Unmarshal([]byte(r.Roles), &inv.Roles); err != nil {
			return nil, fmt.Errorf("sqlstore: invite roles: %w", err)
		}
		out = append(out, inv)
	}
	slices.SortFunc(out, func(a, b identity.Invite) int {
		if c := a.Expires.Compare(b.Expires); c != 0 {
			return c
		}
		return bytes.Compare(a.TokenHash[:], b.TokenHash[:])
	})
	return out, nil
}

func (s *Users) DropInvite(ctx context.Context, tokenHash [32]byte) error {
	res, err := s.exec(ctx, `DELETE FROM scorix_invite WHERE token_hash = ?`, tokenHash[:])
	if err != nil {
		return fmt.Errorf("sqlstore: drop invite: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("sqlstore: drop invite: %w", err)
	} else if n == 0 {
		return identity.ErrNoInvite
	}
	return nil
}

func (s *Users) PutReset(ctx context.Context, r identity.PasswordReset) error {
	_, err := s.exec(ctx, `INSERT INTO scorix_password_reset (token_hash, user_id, expires, used) VALUES (?, ?, ?, ?)
ON CONFLICT (token_hash) DO UPDATE SET user_id = excluded.user_id, expires = excluded.expires, used = excluded.used`,
		r.TokenHash[:], r.UserID, micro(r.Expires), usedMicro(r.Used))
	if err != nil {
		return fmt.Errorf("sqlstore: put password reset: %w", err)
	}
	return nil
}

func (s *Users) ConsumeReset(ctx context.Context, tokenHash [32]byte, now time.Time) (identity.PasswordReset, error) {
	var (
		r       = identity.PasswordReset{TokenHash: tokenHash, Used: now}
		expires int64
	)
	err := onDB(ctx, s.DB).QueryRowContext(ctx, s.DB.Rebind(`UPDATE scorix_password_reset SET used = ?
WHERE token_hash = ? AND used = 0 AND expires > ? RETURNING user_id, expires`), micro(now), tokenHash[:], micro(now)).
		Scan(&r.UserID, &expires)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return identity.PasswordReset{}, identity.ErrNoReset
	case err != nil:
		return identity.PasswordReset{}, fmt.Errorf("sqlstore: consume password reset: %w", err)
	}
	r.Expires = fromMicro(expires)
	return r, nil
}

func (s *Users) DropResets(ctx context.Context, userID string) error {
	if _, err := s.exec(ctx, `DELETE FROM scorix_password_reset WHERE user_id = ?`, userID); err != nil {
		return fmt.Errorf("sqlstore: drop password resets: %w", err)
	}
	return nil
}

func (s *Users) SweepResets(ctx context.Context, now time.Time) (int, error) {
	res, err := s.exec(ctx, `DELETE FROM scorix_password_reset WHERE used <> 0 OR expires <= ?`, micro(now))
	if err != nil {
		return 0, fmt.Errorf("sqlstore: sweep password resets: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("sqlstore: sweep password resets: %w", err)
	}
	return int(n), nil
}
