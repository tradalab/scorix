package sqlstore

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/secrets"
)

// Pending is an identity.PendingStore on scorix_pending, so a sign-in begun on one replica finishes
// on another. Values are sealed with Seal, or without it by a key only this process holds, so a
// step then finishes on no other process. Now, when set, is the clock expiry is judged by.
type Pending struct {
	DB   *sqlx.DB
	Seal *secrets.Store
	Now  func() time.Time
}

var _ identity.PendingStore = (*Pending)(nil)

func NewPending(db *sqlx.DB, seal *secrets.Store) *Pending { return &Pending{DB: db, Seal: seal} }

func (s *Pending) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Pending) postgres() bool {
	switch s.DB.DriverName() {
	case "pgx", "postgres":
		return true
	}
	return false
}

var processSeal = sync.OnceValues(func() (*secrets.Store, error) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	return secrets.NewWithKey(key)
})

func (s *Pending) sealer() (*secrets.Store, error) {
	if s.Seal != nil {
		return s.Seal, nil
	}
	return processSeal()
}

func (s *Pending) seal(v []byte) (string, error) {
	k, err := s.sealer()
	if err != nil {
		return "", err
	}
	return k.EncryptString(string(v))
}

func (s *Pending) open(v string) ([]byte, error) {
	k, err := s.sealer()
	if err != nil {
		return nil, err
	}
	plain, err := k.DecryptString(v)
	return []byte(plain), err
}

func (s *Pending) Put(ctx context.Context, p identity.Pending) (err error) {
	value, err := s.seal(p.Value)
	if err != nil {
		return fmt.Errorf("sqlstore: put pending: %w", err)
	}
	tx, commit, rollback, err := begin(ctx, s.DB)
	if err != nil {
		return fmt.Errorf("sqlstore: put pending: %w", err)
	}
	defer func() {
		if err != nil {
			_ = rollback()
		}
	}()
	q := func(query string) string { return tx.Rebind(query) }
	if s.postgres() {
		if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('scorix_pending:' || $1))`, p.Kind); err != nil {
			return fmt.Errorf("sqlstore: put pending: %w", err)
		}
	}
	if _, err = tx.ExecContext(ctx, q(`DELETE FROM scorix_pending WHERE kind = ? AND expires_at <= ?`), p.Kind, micro(s.now())); err != nil {
		return fmt.Errorf("sqlstore: put pending: %w", err)
	}
	var replacing int
	if err = tx.GetContext(ctx, &replacing, q(`SELECT COUNT(*) FROM scorix_pending WHERE kind = ? AND id = ?`), p.Kind, p.Key); err != nil {
		return fmt.Errorf("sqlstore: put pending: %w", err)
	}
	if replacing == 0 {
		if err = s.makeRoom(ctx, tx, p); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, q(`INSERT INTO scorix_pending (kind, id, ip, value, attempts, expires_at) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (kind, id) DO UPDATE SET ip = excluded.ip, value = excluded.value, attempts = excluded.attempts, expires_at = excluded.expires_at`),
		p.Kind, p.Key, p.IP, value, p.Attempts, micro(p.Expires)); err != nil {
		return fmt.Errorf("sqlstore: put pending: %w", err)
	}
	if err = commit(); err != nil {
		return fmt.Errorf("sqlstore: put pending: %w", err)
	}
	return nil
}

func (s *Pending) makeRoom(ctx context.Context, tx *sqlx.Tx, p identity.Pending) error {
	q := func(query string) string { return tx.Rebind(query) }
	dropOldest := func(where string, args ...any) error {
		_, err := tx.ExecContext(ctx, q(`DELETE FROM scorix_pending WHERE kind = ? AND id = (
			SELECT id FROM scorix_pending WHERE kind = ? `+where+` ORDER BY expires_at, id LIMIT 1)`), append([]any{p.Kind, p.Kind}, args...)...)
		return err
	}
	if p.IP != "" {
		var ofIP int
		if err := tx.GetContext(ctx, &ofIP, q(`SELECT COUNT(*) FROM scorix_pending WHERE kind = ? AND ip = ?`), p.Kind, p.IP); err != nil {
			return fmt.Errorf("sqlstore: put pending: %w", err)
		}
		if ofIP >= identity.PendingPerIP {
			if err := dropOldest(`AND ip = ?`, p.IP); err != nil {
				return fmt.Errorf("sqlstore: put pending: %w", err)
			}
			return nil
		}
	}
	var held int
	if err := tx.GetContext(ctx, &held, q(`SELECT COUNT(*) FROM scorix_pending WHERE kind = ?`), p.Kind); err != nil {
		return fmt.Errorf("sqlstore: put pending: %w", err)
	}
	switch {
	case held < identity.PendingLimit:
		return nil
	case !p.Evict:
		return identity.ErrPendingFull
	}
	if err := dropOldest(``); err != nil {
		return fmt.Errorf("sqlstore: put pending: %w", err)
	}
	return nil
}

type pendingRow struct {
	IP       string `db:"ip"`
	Value    string `db:"value"`
	Attempts int    `db:"attempts"`
	Expires  int64  `db:"expires_at"`
}

func (s *Pending) row(kind, key string, r pendingRow, now time.Time) (identity.Pending, error) {
	p := identity.Pending{Kind: kind, Key: key, IP: r.IP, Attempts: r.Attempts, Expires: fromMicro(r.Expires)}
	if !now.Before(p.Expires) {
		return identity.Pending{}, identity.ErrNoPending
	}
	v, err := s.open(r.Value)
	if err != nil {
		return identity.Pending{}, fmt.Errorf("sqlstore: open pending: %w", err)
	}
	p.Value = v
	return p, nil
}

func (s *Pending) Get(ctx context.Context, kind, key string, now time.Time) (identity.Pending, error) {
	var r pendingRow
	err := onDB(ctx, s.DB).GetContext(ctx, &r, s.DB.Rebind(`SELECT ip, value, attempts, expires_at FROM scorix_pending WHERE kind = ? AND id = ?`), kind, key)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return identity.Pending{}, identity.ErrNoPending
	case err != nil:
		return identity.Pending{}, fmt.Errorf("sqlstore: get pending: %w", err)
	}
	return s.row(kind, key, r, now)
}

func (s *Pending) Take(ctx context.Context, kind, key string, now time.Time) (identity.Pending, error) {
	var r pendingRow
	err := onDB(ctx, s.DB).GetContext(ctx, &r, s.DB.Rebind(`DELETE FROM scorix_pending WHERE kind = ? AND id = ? RETURNING ip, value, attempts, expires_at`), kind, key)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return identity.Pending{}, identity.ErrNoPending
	case err != nil:
		return identity.Pending{}, fmt.Errorf("sqlstore: take pending: %w", err)
	}
	return s.row(kind, key, r, now)
}

func (s *Pending) Fail(ctx context.Context, kind, key string) (int, error) {
	var n int
	err := onDB(ctx, s.DB).GetContext(ctx, &n, s.DB.Rebind(`UPDATE scorix_pending SET attempts = attempts + 1 WHERE kind = ? AND id = ? RETURNING attempts`), kind, key)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return 0, identity.ErrNoPending
	case err != nil:
		return 0, fmt.Errorf("sqlstore: fail pending: %w", err)
	}
	return n, nil
}

func (s *Pending) Delete(ctx context.Context, kind, key string) error {
	if _, err := onDB(ctx, s.DB).ExecContext(ctx, s.DB.Rebind(`DELETE FROM scorix_pending WHERE kind = ? AND id = ?`), kind, key); err != nil {
		return fmt.Errorf("sqlstore: delete pending: %w", err)
	}
	return nil
}
