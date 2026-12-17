package sqlstore

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/secrets"
)

// MFA is an identity.MFAStore on db, run through Migrate first. With Seal set factor secrets are
// sealed at rest; without it they are stored as base64.
type MFA struct {
	DB   *sqlx.DB
	Seal *secrets.Store
}

// NewMFA is MFA on db; seal may be nil.
func NewMFA(db *sqlx.DB, seal *secrets.Store) *MFA { return &MFA{DB: db, Seal: seal} }

var _ identity.MFAStore = (*MFA)(nil)

const factorColumns = `user_id, kind, secret, last_step, label, created`

func (s *MFA) exec(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return onDB(ctx, s.DB).ExecContext(ctx, s.DB.Rebind(query), args...)
}

func (s *MFA) PutFactor(ctx context.Context, f identity.Factor) error {
	secret := base64.StdEncoding.EncodeToString(f.Secret)
	if s.Seal != nil {
		var err error
		if secret, err = s.Seal.EncryptString(secret); err != nil {
			return fmt.Errorf("sqlstore: seal factor secret: %w", err)
		}
	}
	_, err := s.exec(ctx, `INSERT INTO scorix_mfa (`+factorColumns+`) VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT (user_id, kind) DO UPDATE SET secret = excluded.secret, last_step = excluded.last_step,
 label = excluded.label, created = excluded.created`,
		f.UserID, f.Kind, secret, f.LastStep, f.Label, micro(f.Created))
	if err != nil {
		return fmt.Errorf("sqlstore: put factor: %w", err)
	}
	return nil
}

func (s *MFA) scanFactor(r row) (identity.Factor, error) {
	var (
		f       identity.Factor
		secret  string
		created int64
	)
	if err := r.Scan(&f.UserID, &f.Kind, &secret, &f.LastStep, &f.Label, &created); err != nil {
		return identity.Factor{}, err
	}
	if s.Seal != nil {
		var err error
		if secret, err = s.Seal.DecryptString(secret); err != nil {
			return identity.Factor{}, fmt.Errorf("sqlstore: open factor secret: %w", err)
		}
	}
	raw, err := base64.StdEncoding.DecodeString(secret)
	if err != nil {
		return identity.Factor{}, fmt.Errorf("sqlstore: factor secret: %w", err)
	}
	f.Secret, f.Created = raw, fromMicro(created)
	return f, nil
}

func (s *MFA) Factor(ctx context.Context, userID, kind string) (identity.Factor, error) {
	r := onDB(ctx, s.DB).QueryRowContext(ctx, s.DB.Rebind(`SELECT `+factorColumns+` FROM scorix_mfa WHERE user_id = ? AND kind = ?`), userID, kind)
	f, err := s.scanFactor(r)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return identity.Factor{}, identity.ErrNoFactor
	case err != nil:
		return identity.Factor{}, fmt.Errorf("sqlstore: get factor: %w", err)
	}
	return f, nil
}

func (s *MFA) Factors(ctx context.Context, userID string) ([]identity.Factor, error) {
	rows, err := onDB(ctx, s.DB).QueryContext(ctx, s.DB.Rebind(`SELECT `+factorColumns+` FROM scorix_mfa WHERE user_id = ? ORDER BY kind`), userID)
	if err != nil {
		return nil, fmt.Errorf("sqlstore: list factors: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []identity.Factor{}
	for rows.Next() {
		f, err := s.scanFactor(rows)
		if err != nil {
			return nil, fmt.Errorf("sqlstore: list factors: %w", err)
		}
		out = append(out, f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlstore: list factors: %w", err)
	}
	return out, nil
}

func (s *MFA) AdvanceStep(ctx context.Context, userID, kind string, step int64) error {
	res, err := s.exec(ctx, `UPDATE scorix_mfa SET last_step = ? WHERE user_id = ? AND kind = ? AND last_step < ?`, step, userID, kind, step)
	if err != nil {
		return fmt.Errorf("sqlstore: advance step: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("sqlstore: advance step: %w", err)
	} else if n == 1 {
		return nil
	}
	if _, err := s.Factor(ctx, userID, kind); err != nil {
		return err
	}
	return identity.ErrStepUsed
}

func (s *MFA) DeleteFactor(ctx context.Context, userID, kind string) error {
	if _, err := s.exec(ctx, `DELETE FROM scorix_mfa WHERE user_id = ? AND kind = ?`, userID, kind); err != nil {
		return fmt.Errorf("sqlstore: delete factor: %w", err)
	}
	return nil
}

func (s *MFA) SetRecoveryCodes(ctx context.Context, userID string, hashes [][]byte) error {
	tx, commit, rollback, err := begin(ctx, s.DB)
	if err != nil {
		return fmt.Errorf("sqlstore: set recovery codes: %w", err)
	}
	defer func() { _ = rollback() }()
	if _, err := tx.ExecContext(ctx, tx.Rebind(`DELETE FROM scorix_recovery WHERE user_id = ?`), userID); err != nil {
		return fmt.Errorf("sqlstore: set recovery codes: %w", err)
	}
	for _, h := range hashes {
		if _, err := tx.ExecContext(ctx, tx.Rebind(`INSERT INTO scorix_recovery (user_id, hash, used) VALUES (?, ?, 0)
ON CONFLICT (user_id, hash) DO NOTHING`), userID, h); err != nil {
			return fmt.Errorf("sqlstore: set recovery codes: %w", err)
		}
	}
	if err := commit(); err != nil {
		return fmt.Errorf("sqlstore: set recovery codes: %w", err)
	}
	return nil
}

func (s *MFA) RecoveryCodes(ctx context.Context, userID string) ([]identity.RecoveryCode, error) {
	rows, err := onDB(ctx, s.DB).QueryContext(ctx, s.DB.Rebind(`SELECT hash, used FROM scorix_recovery WHERE user_id = ? ORDER BY hash`), userID)
	if err != nil {
		return nil, fmt.Errorf("sqlstore: list recovery codes: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []identity.RecoveryCode{}
	for rows.Next() {
		var (
			hash []byte
			used int64
			c    identity.RecoveryCode
		)
		if err := rows.Scan(&hash, &used); err != nil {
			return nil, fmt.Errorf("sqlstore: list recovery codes: %w", err)
		}
		c.Hash, c.Used = hash, fromMicro(used)
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlstore: list recovery codes: %w", err)
	}
	return out, nil
}

func (s *MFA) UseRecoveryCode(ctx context.Context, userID string, hash []byte, at time.Time) error {
	res, err := s.exec(ctx, `UPDATE scorix_recovery SET used = ? WHERE user_id = ? AND hash = ? AND used = 0`, micro(at), userID, hash)
	if err != nil {
		return fmt.Errorf("sqlstore: use recovery code: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("sqlstore: use recovery code: %w", err)
	} else if n == 0 {
		return identity.ErrNoRecoveryCode
	}
	return nil
}

func (s *MFA) DeleteFactors(ctx context.Context, userID string) error {
	tx, commit, rollback, err := begin(ctx, s.DB)
	if err != nil {
		return fmt.Errorf("sqlstore: delete factors: %w", err)
	}
	defer func() { _ = rollback() }()
	for _, q := range []string{`DELETE FROM scorix_mfa WHERE user_id = ?`, `DELETE FROM scorix_recovery WHERE user_id = ?`} {
		if _, err := tx.ExecContext(ctx, tx.Rebind(q), userID); err != nil {
			return fmt.Errorf("sqlstore: delete factors: %w", err)
		}
	}
	if err := commit(); err != nil {
		return fmt.Errorf("sqlstore: delete factors: %w", err)
	}
	return nil
}

func (s *MFA) WithTOTP(ctx context.Context, userIDs []string) (map[string]bool, error) {
	out := map[string]bool{}
	if len(userIDs) == 0 {
		return out, nil
	}
	query, args, err := sqlx.In(`SELECT DISTINCT user_id FROM scorix_mfa WHERE kind = ? AND user_id IN (?)`, identity.FactorTOTP, userIDs)
	if err != nil {
		return nil, fmt.Errorf("sqlstore: users with totp: %w", err)
	}
	var ids []string
	if err := onDB(ctx, s.DB).SelectContext(ctx, &ids, s.DB.Rebind(query), args...); err != nil {
		return nil, fmt.Errorf("sqlstore: users with totp: %w", err)
	}
	for _, id := range ids {
		out[id] = true
	}
	return out, nil
}
