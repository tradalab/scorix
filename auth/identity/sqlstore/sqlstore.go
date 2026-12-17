// Package sqlstore keeps identity state in the app's own database, SQLite or Postgres, in
// tables prefixed scorix_ whose migrations are versioned apart from the app's.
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
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/secrets"
)

// Store is an identity.SessionStore on db, run through Migrate first. With Seal set the OIDC
// id_token is sealed at rest; without it the token is stored as given.
type Store struct {
	DB   *sqlx.DB
	Seal *secrets.Store
}

// New is a Store on db; seal may be nil.
func New(db *sqlx.DB, seal *secrets.Store) *Store {
	return &Store{DB: db, Seal: seal}
}

var _ identity.SessionStore = (*Store)(nil)

const sessionColumns = `id, principal_kind, principal_id, info, groups, stamp, oidc_sub, oidc_sid, id_token, ip, user_agent, created, seen, expires`

type authInfo struct {
	Acr      string   `json:"acr,omitempty"`
	Amr      []string `json:"amr,omitempty"`
	AuthTime int64    `json:"auth_time,omitempty"`
	Session  string   `json:"session,omitempty"`
}

func (s *Store) exec(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return onDB(ctx, s.DB).ExecContext(ctx, s.DB.Rebind(query), args...)
}

func micro(t time.Time) int64 { return t.UnixMicro() }

func fromMicro(v int64) time.Time {
	if v == 0 {
		return time.Time{}
	}
	return time.UnixMicro(v)
}

func (s *Store) Put(ctx context.Context, sess identity.Session) error {
	info := authInfo{Acr: sess.Info.Acr, Amr: sess.Info.Amr, Session: sess.Info.Session}
	if !sess.Info.AuthTime.IsZero() {
		info.AuthTime = micro(sess.Info.AuthTime)
	}
	infoJSON, err := json.Marshal(info)
	if err != nil {
		return err
	}
	groups := sess.Groups
	if groups == nil {
		groups = []string{}
	}
	groupsJSON, err := json.Marshal(groups)
	if err != nil {
		return err
	}
	token := sess.IDToken
	if s.Seal != nil {
		if token, err = s.Seal.EncryptString(token); err != nil {
			return fmt.Errorf("sqlstore: seal id_token: %w", err)
		}
	}
	_, err = s.exec(ctx, `INSERT INTO scorix_session (`+sessionColumns+`)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (id) DO UPDATE SET principal_kind = excluded.principal_kind, principal_id = excluded.principal_id,
 info = excluded.info, groups = excluded.groups, stamp = excluded.stamp, oidc_sub = excluded.oidc_sub, oidc_sid = excluded.oidc_sid,
 id_token = excluded.id_token, ip = excluded.ip, user_agent = excluded.user_agent,
 created = excluded.created, seen = excluded.seen, expires = excluded.expires`,
		sess.ID[:], string(sess.Principal.Kind), sess.Principal.ID, string(infoJSON), string(groupsJSON), sess.Stamp,
		sess.Subject, sess.SID, token, sess.IP, sess.UserAgent, micro(sess.Created), micro(sess.Seen), micro(sess.Expires))
	if err != nil {
		return fmt.Errorf("sqlstore: put session: %w", err)
	}
	return nil
}

type row interface{ Scan(dest ...any) error }

func (s *Store) scan(r row) (identity.Session, error) {
	var (
		sess                   identity.Session
		id                     []byte
		kind, info, groups     string
		created, seen, expires int64
		stamp, sub, sid, token string
		ip                     string
		agent, principalID     string
	)
	if err := r.Scan(&id, &kind, &principalID, &info, &groups, &stamp, &sub, &sid, &token, &ip, &agent, &created, &seen, &expires); err != nil {
		return identity.Session{}, err
	}
	if len(id) != len(sess.ID) {
		return identity.Session{}, fmt.Errorf("sqlstore: session id is %d bytes, want %d", len(id), len(sess.ID))
	}
	copy(sess.ID[:], id)
	var ai authInfo
	if err := json.Unmarshal([]byte(info), &ai); err != nil {
		return identity.Session{}, fmt.Errorf("sqlstore: session info: %w", err)
	}
	if err := json.Unmarshal([]byte(groups), &sess.Groups); err != nil {
		return identity.Session{}, fmt.Errorf("sqlstore: session groups: %w", err)
	}
	if s.Seal != nil {
		var err error
		if token, err = s.Seal.DecryptString(token); err != nil {
			return identity.Session{}, fmt.Errorf("sqlstore: open id_token: %w", err)
		}
	}
	sess.Principal = kernel.Principal{Kind: kernel.Kind(kind), ID: principalID}
	sess.Info = kernel.AuthInfo{Acr: ai.Acr, Amr: ai.Amr, AuthTime: fromMicro(ai.AuthTime), Session: ai.Session}
	sess.Stamp, sess.Subject, sess.SID, sess.IDToken, sess.IP, sess.UserAgent = stamp, sub, sid, token, ip, agent
	sess.Created, sess.Seen, sess.Expires = fromMicro(created), fromMicro(seen), fromMicro(expires)
	return sess, nil
}

func (s *Store) Get(ctx context.Context, id [32]byte) (identity.Session, error) {
	r := onDB(ctx, s.DB).QueryRowContext(ctx, s.DB.Rebind(`SELECT `+sessionColumns+` FROM scorix_session WHERE id = ?`), id[:])
	sess, err := s.scan(r)
	if errors.Is(err, sql.ErrNoRows) {
		return identity.Session{}, identity.ErrNoSession
	}
	if err != nil {
		return identity.Session{}, fmt.Errorf("sqlstore: get session: %w", err)
	}
	return sess, nil
}

func (s *Store) Touch(ctx context.Context, id [32]byte, seen time.Time) error {
	res, err := s.exec(ctx, `UPDATE scorix_session SET seen = ? WHERE id = ? AND seen < ?`, micro(seen), id[:], micro(seen))
	if err != nil {
		return fmt.Errorf("sqlstore: touch session: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		if _, err := s.Get(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) Restamp(ctx context.Context, id [32]byte, stamp string) error {
	if _, err := s.exec(ctx, `UPDATE scorix_session SET stamp = ? WHERE id = ?`, stamp, id[:]); err != nil {
		return fmt.Errorf("sqlstore: restamp session: %w", err)
	}
	return nil
}

func (s *Store) Delete(ctx context.Context, id [32]byte) error {
	if _, err := s.exec(ctx, `DELETE FROM scorix_session WHERE id = ?`, id[:]); err != nil {
		return fmt.Errorf("sqlstore: delete session: %w", err)
	}
	return nil
}

func (s *Store) BySubject(ctx context.Context, p kernel.Principal) ([]identity.Session, error) {
	rows, err := onDB(ctx, s.DB).QueryContext(ctx, s.DB.Rebind(`SELECT `+sessionColumns+` FROM scorix_session
WHERE principal_kind = ? AND principal_id = ? ORDER BY created`), string(p.Kind), p.ID)
	if err != nil {
		return nil, fmt.Errorf("sqlstore: list sessions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []identity.Session
	for rows.Next() {
		sess, err := s.scan(rows)
		if err != nil {
			return nil, fmt.Errorf("sqlstore: list sessions: %w", err)
		}
		out = append(out, sess)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlstore: list sessions: %w", err)
	}
	return out, nil
}

func (s *Store) deleted(ctx context.Context, what, query string, args ...any) (int, error) {
	res, err := s.exec(ctx, query, args...)
	if err != nil {
		return 0, fmt.Errorf("sqlstore: %s: %w", what, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("sqlstore: %s: %w", what, err)
	}
	return int(n), nil
}

func (s *Store) DeleteBySubject(ctx context.Context, p kernel.Principal) (int, error) {
	return s.deleted(ctx, "end sessions", `DELETE FROM scorix_session WHERE principal_kind = ? AND principal_id = ?`, string(p.Kind), p.ID)
}

func (s *Store) DeleteByOIDCSubject(ctx context.Context, sub string) (int, error) {
	if sub == "" {
		return 0, nil
	}
	return s.deleted(ctx, "end oidc sessions", `DELETE FROM scorix_session WHERE oidc_sub = ?`, sub)
}

func (s *Store) DeleteByOIDCSession(ctx context.Context, sid string) (int, error) {
	if sid == "" {
		return 0, nil
	}
	return s.deleted(ctx, "end oidc sessions", `DELETE FROM scorix_session WHERE oidc_sid = ?`, sid)
}

func (s *Store) DeleteByOIDCSubjectWithoutSID(ctx context.Context, sub string) (int, error) {
	if sub == "" {
		return 0, nil
	}
	return s.deleted(ctx, "end oidc sessions", `DELETE FROM scorix_session WHERE oidc_sub = ? AND oidc_sid = ''`, sub)
}

func (s *Store) Sweep(ctx context.Context, now time.Time) (int, error) {
	return s.deleted(ctx, "sweep sessions", `DELETE FROM scorix_session WHERE expires < ?`, micro(now))
}
