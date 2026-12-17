package sqlstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/tradalab/scorix/auth/identity"
)

// Passkeys is an identity.PasskeyStore on db, run through Migrate first.
type Passkeys struct {
	DB *sqlx.DB
}

// NewPasskeys is Passkeys on db.
func NewPasskeys(db *sqlx.DB) *Passkeys { return &Passkeys{DB: db} }

var _ identity.PasskeyStore = (*Passkeys)(nil)

const passkeyColumns = `credential_id, user_id, public_key, sign_count, transports, aaguid, backup_eligible, backup_state, label, created, last_used, attachment`

func (s *Passkeys) exec(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return onDB(ctx, s.DB).ExecContext(ctx, s.DB.Rebind(query), args...)
}

func orEmpty(b []byte) []byte {
	if b == nil {
		return []byte{}
	}
	return b
}

func (s *Passkeys) Put(ctx context.Context, p identity.Passkey) error {
	transports := p.Transports
	if transports == nil {
		transports = []string{}
	}
	raw, err := json.Marshal(transports)
	if err != nil {
		return err
	}
	res, err := s.exec(ctx, `INSERT INTO scorix_passkey (`+passkeyColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (credential_id) DO NOTHING`,
		p.CredentialID, p.UserID, orEmpty(p.PublicKey), int64(p.SignCount), string(raw), orEmpty(p.AAGUID),
		p.BackupEligible, p.BackupState, p.Label, micro(p.Created), usedMicro(p.LastUsed), p.Attachment)
	if err != nil {
		return fmt.Errorf("sqlstore: put passkey: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("sqlstore: put passkey: %w", err)
	} else if n == 0 {
		return identity.ErrPasskeyTaken
	}
	return nil
}

func scanPasskey(r row) (identity.Passkey, error) {
	var (
		p                       identity.Passkey
		count, created, used    int64
		transports              string
		eligible, backupState   bool
		credentialID, publicKey []byte
		aaguid                  []byte
	)
	if err := r.Scan(&credentialID, &p.UserID, &publicKey, &count, &transports, &aaguid, &eligible, &backupState, &p.Label, &created, &used, &p.Attachment); err != nil {
		return identity.Passkey{}, err
	}
	if err := json.Unmarshal([]byte(transports), &p.Transports); err != nil {
		return identity.Passkey{}, fmt.Errorf("sqlstore: passkey transports: %w", err)
	}
	if p.Transports == nil {
		p.Transports = []string{}
	}
	if len(aaguid) > 0 {
		p.AAGUID = aaguid
	}
	p.CredentialID, p.PublicKey = credentialID, publicKey
	p.SignCount, p.BackupEligible, p.BackupState = uint32(count), eligible, backupState
	p.Created, p.LastUsed = fromMicro(created), fromMicro(used)
	return p, nil
}

func (s *Passkeys) List(ctx context.Context, userID string) ([]identity.Passkey, error) {
	rows, err := onDB(ctx, s.DB).QueryContext(ctx, s.DB.Rebind(`SELECT `+passkeyColumns+` FROM scorix_passkey WHERE user_id = ? ORDER BY created, credential_id`), userID)
	if err != nil {
		return nil, fmt.Errorf("sqlstore: list passkeys: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []identity.Passkey{}
	for rows.Next() {
		p, err := scanPasskey(rows)
		if err != nil {
			return nil, fmt.Errorf("sqlstore: list passkeys: %w", err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlstore: list passkeys: %w", err)
	}
	return out, nil
}

func (s *Passkeys) ByCredentialID(ctx context.Context, credentialID []byte) (identity.Passkey, error) {
	r := onDB(ctx, s.DB).QueryRowContext(ctx, s.DB.Rebind(`SELECT `+passkeyColumns+` FROM scorix_passkey WHERE credential_id = ?`), credentialID)
	p, err := scanPasskey(r)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return identity.Passkey{}, identity.ErrNoPasskey
	case err != nil:
		return identity.Passkey{}, fmt.Errorf("sqlstore: get passkey: %w", err)
	}
	return p, nil
}

func (s *Passkeys) UpdateSignCount(ctx context.Context, credentialID []byte, count uint32, backupState bool, at time.Time) error {
	n := int64(count)
	res, err := s.exec(ctx, `UPDATE scorix_passkey SET sign_count = ?, backup_state = ?, last_used = ?
WHERE credential_id = ? AND (sign_count < ? OR (sign_count = 0 AND ?))`, n, backupState, usedMicro(at), credentialID, n, count == 0)
	if err != nil {
		return fmt.Errorf("sqlstore: update passkey sign count: %w", err)
	}
	if rows, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("sqlstore: update passkey sign count: %w", err)
	} else if rows == 1 {
		return nil
	}
	if _, err := s.ByCredentialID(ctx, credentialID); err != nil {
		return err
	}
	return identity.ErrSignCountStale
}

func (s *Passkeys) owned(ctx context.Context, what, query string, args ...any) error {
	res, err := s.exec(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("sqlstore: %s: %w", what, err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("sqlstore: %s: %w", what, err)
	} else if n == 0 {
		return identity.ErrNoPasskey
	}
	return nil
}

func (s *Passkeys) Rename(ctx context.Context, userID string, credentialID []byte, label string) error {
	return s.owned(ctx, "rename passkey", `UPDATE scorix_passkey SET label = ? WHERE credential_id = ? AND user_id = ?`, label, credentialID, userID)
}

func (s *Passkeys) Delete(ctx context.Context, userID string, credentialID []byte) error {
	return s.owned(ctx, "delete passkey", `DELETE FROM scorix_passkey WHERE credential_id = ? AND user_id = ?`, credentialID, userID)
}

func (s *Passkeys) DeleteAll(ctx context.Context, userID string) (int, error) {
	res, err := s.exec(ctx, `DELETE FROM scorix_passkey WHERE user_id = ?`, userID)
	if err != nil {
		return 0, fmt.Errorf("sqlstore: delete passkeys: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("sqlstore: delete passkeys: %w", err)
	}
	return int(n), nil
}

func (s *Passkeys) Count(ctx context.Context, userIDs []string) (map[string]int, error) {
	out := map[string]int{}
	if len(userIDs) == 0 {
		return out, nil
	}
	query, args, err := sqlx.In(`SELECT user_id, COUNT(*) FROM scorix_passkey WHERE user_id IN (?) GROUP BY user_id`, userIDs)
	if err != nil {
		return nil, fmt.Errorf("sqlstore: count passkeys: %w", err)
	}
	rows, err := onDB(ctx, s.DB).QueryContext(ctx, s.DB.Rebind(query), args...)
	if err != nil {
		return nil, fmt.Errorf("sqlstore: count passkeys: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			id string
			n  int
		)
		if err := rows.Scan(&id, &n); err != nil {
			return nil, fmt.Errorf("sqlstore: count passkeys: %w", err)
		}
		out[id] = n
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlstore: count passkeys: %w", err)
	}
	return out, nil
}
