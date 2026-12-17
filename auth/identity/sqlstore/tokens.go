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

// Tokens is an identity.TokenStore on db, run through Migrate first.
type Tokens struct {
	DB *sqlx.DB
}

// NewTokens is Tokens on db.
func NewTokens(db *sqlx.DB) *Tokens { return &Tokens{DB: db} }

var _ identity.TokenStore = (*Tokens)(nil)

const tokenColumns = `hash, user_id, name, abilities, expires, last_used, created`

func (s *Tokens) exec(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return onDB(ctx, s.DB).ExecContext(ctx, s.DB.Rebind(query), args...)
}

func (s *Tokens) PutToken(ctx context.Context, t identity.Token) error {
	abilities := t.Abilities
	if abilities == nil {
		abilities = []string{}
	}
	raw, err := json.Marshal(abilities)
	if err != nil {
		return err
	}
	_, err = s.exec(ctx, `INSERT INTO scorix_token (`+tokenColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (hash) DO UPDATE SET user_id = excluded.user_id, name = excluded.name, abilities = excluded.abilities,
 expires = excluded.expires, last_used = excluded.last_used, created = excluded.created`,
		t.Hash[:], t.UserID, t.Name, string(raw), usedMicro(t.Expires), usedMicro(t.LastUsed), micro(t.Created))
	if err != nil {
		return fmt.Errorf("sqlstore: put token: %w", err)
	}
	return nil
}

func scanToken(r row) (identity.Token, error) {
	var (
		t                         identity.Token
		hash                      []byte
		abilities                 string
		expires, lastUsed, create int64
	)
	if err := r.Scan(&hash, &t.UserID, &t.Name, &abilities, &expires, &lastUsed, &create); err != nil {
		return identity.Token{}, err
	}
	if len(hash) != len(t.Hash) {
		return identity.Token{}, fmt.Errorf("sqlstore: token hash is %d bytes, want %d", len(hash), len(t.Hash))
	}
	copy(t.Hash[:], hash)
	if err := json.Unmarshal([]byte(abilities), &t.Abilities); err != nil {
		return identity.Token{}, fmt.Errorf("sqlstore: token abilities: %w", err)
	}
	t.Expires, t.LastUsed, t.Created = fromMicro(expires), fromMicro(lastUsed), fromMicro(create)
	return t, nil
}

func (s *Tokens) Token(ctx context.Context, hash [32]byte) (identity.Token, error) {
	r := onDB(ctx, s.DB).QueryRowContext(ctx, s.DB.Rebind(`SELECT `+tokenColumns+` FROM scorix_token WHERE hash = ?`), hash[:])
	t, err := scanToken(r)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return identity.Token{}, identity.ErrNoToken
	case err != nil:
		return identity.Token{}, fmt.Errorf("sqlstore: get token: %w", err)
	}
	return t, nil
}

func (s *Tokens) Tokens(ctx context.Context, userID string) ([]identity.Token, error) {
	rows, err := onDB(ctx, s.DB).QueryContext(ctx, s.DB.Rebind(`SELECT `+tokenColumns+` FROM scorix_token WHERE user_id = ? ORDER BY created, hash`), userID)
	if err != nil {
		return nil, fmt.Errorf("sqlstore: list tokens: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []identity.Token{}
	for rows.Next() {
		t, err := scanToken(rows)
		if err != nil {
			return nil, fmt.Errorf("sqlstore: list tokens: %w", err)
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlstore: list tokens: %w", err)
	}
	return out, nil
}

func (s *Tokens) Touch(ctx context.Context, hash [32]byte, at time.Time) error {
	if _, err := s.exec(ctx, `UPDATE scorix_token SET last_used = ? WHERE hash = ? AND last_used < ?`, micro(at), hash[:], micro(at)); err != nil {
		return fmt.Errorf("sqlstore: touch token: %w", err)
	}
	return nil
}

func (s *Tokens) DeleteToken(ctx context.Context, hash [32]byte) error {
	res, err := s.exec(ctx, `DELETE FROM scorix_token WHERE hash = ?`, hash[:])
	if err != nil {
		return fmt.Errorf("sqlstore: delete token: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("sqlstore: delete token: %w", err)
	} else if n == 0 {
		return identity.ErrNoToken
	}
	return nil
}

func (s *Tokens) DeleteTokens(ctx context.Context, userID string) (int, error) {
	res, err := s.exec(ctx, `DELETE FROM scorix_token WHERE user_id = ?`, userID)
	if err != nil {
		return 0, fmt.Errorf("sqlstore: delete tokens: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("sqlstore: delete tokens: %w", err)
	}
	return int(n), nil
}
