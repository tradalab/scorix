package local

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/authz"
)

// SQLRelations is Relations on the scorix_grant and scorix_resource_parent tables of db,
// made by Migrate, on SQLite or Postgres. Now is the clock expiries are read
// against, time.Now when nil.
type SQLRelations struct {
	DB  *sqlx.DB
	Now func() time.Time
}

func (s *SQLRelations) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func expiry(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMicro()
}

func (s *SQLRelations) conn(ctx context.Context) (sqlx.ExtContext, error) {
	tx, err := identity.TxFor(ctx, s.DB.DB, func(ctx context.Context) (identity.Tx, error) { return s.DB.BeginTxx(ctx, nil) })
	if err != nil {
		return nil, err
	}
	if tx != nil {
		return tx.(*sqlx.Tx), nil
	}
	return s.DB, nil
}

func (s *SQLRelations) exec(ctx context.Context, query string, args ...any) (sql.Result, error) {
	c, err := s.conn(ctx)
	if err != nil {
		return nil, err
	}
	return c.ExecContext(ctx, query, args...)
}

func (s *SQLRelations) query(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	c, err := s.conn(ctx)
	if err != nil {
		return nil, err
	}
	return c.QueryContext(ctx, query, args...)
}

// NewSQLRelations is SQLRelations on db.
func NewSQLRelations(db *sqlx.DB) *SQLRelations { return &SQLRelations{DB: db} }

var _ Relations = (*SQLRelations)(nil)

const (
	grantColumns = `subject_kind, subject_id, resource_type, resource_id, role, created_by, created, expires_at`
	chunk        = 200
)

func chunks[T any](all []T, f func([]T) error) error {
	for start := 0; start < len(all); start += chunk {
		if err := f(all[start:min(start+chunk, len(all))]); err != nil {
			return err
		}
	}
	return nil
}

func (s *SQLRelations) grants(ctx context.Context, where string, args ...any) ([]Grant, error) {
	args = append([]any{s.now().UnixMicro()}, args...)
	rows, err := s.query(ctx, s.DB.Rebind(`SELECT `+grantColumns+` FROM scorix_grant WHERE (expires_at = 0 OR expires_at > ?) AND `+where), args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Grant
	for rows.Next() {
		var (
			g       Grant
			kind    string
			created int64
			expires int64
		)
		if err := rows.Scan(&kind, &g.SubjectID, &g.ResourceType, &g.ResourceID, &g.Role, &g.CreatedBy, &created, &expires); err != nil {
			return nil, err
		}
		g.SubjectKind = identity.SubjectKind(kind)
		g.Created = time.UnixMicro(created)
		if expires != 0 {
			g.Expires = time.UnixMicro(expires)
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

func (s *SQLRelations) Grants(ctx context.Context, subjects []Subject, on []authz.Entity) ([]Grant, error) {
	if len(subjects) == 0 || (on != nil && len(on) == 0) {
		return nil, nil
	}
	var (
		who  []string
		args []any
	)
	for _, sub := range subjects {
		who = append(who, `(subject_kind = ? AND subject_id = ?)`)
		args = append(args, string(sub.Kind), sub.ID)
	}
	if on == nil {
		out, err := s.grants(ctx, `(`+strings.Join(who, ` OR `)+`)`, args...)
		if err != nil {
			return nil, fmt.Errorf("authz/local: read grants: %w", err)
		}
		return out, nil
	}
	var out []Grant
	err := chunks(on, func(part []authz.Entity) error {
		var what []string
		partArgs := append([]any{}, args...)
		for _, e := range part {
			what = append(what, `(resource_type = ? AND resource_id IN (?, ?))`)
			partArgs = append(partArgs, e.Type, e.ID, Any)
		}
		got, err := s.grants(ctx, `(`+strings.Join(who, ` OR `)+`) AND (`+strings.Join(what, ` OR `)+`)`, partArgs...)
		out = append(out, got...)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("authz/local: read grants: %w", err)
	}
	return dedupe(out), nil
}

func dedupe(gs []Grant) []Grant {
	seen := map[grantKey]bool{}
	out := gs[:0]
	for _, g := range gs {
		if !seen[keyOf(g)] {
			seen[keyOf(g)] = true
			out = append(out, g)
		}
	}
	return out
}

func (s *SQLRelations) edges(ctx context.Context, rs []authz.Entity, match func(authz.Entity) (string, []any), pick string) ([]authz.Entity, error) {
	seen := map[ref]bool{}
	var out []authz.Entity
	err := chunks(rs, func(part []authz.Entity) error {
		var (
			where []string
			args  []any
		)
		for _, e := range part {
			w, a := match(e)
			where = append(where, w)
			args = append(args, a...)
		}
		rows, err := s.query(ctx, s.DB.Rebind(`SELECT `+pick+` FROM scorix_resource_parent WHERE `+strings.Join(where, ` OR `)), args...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var r ref
			if err := rows.Scan(&r.typ, &r.id); err != nil {
				return err
			}
			if !seen[r] {
				seen[r] = true
				out = append(out, r.entity())
			}
		}
		return rows.Err()
	})
	return out, err
}

func (s *SQLRelations) Parents(ctx context.Context, rs []authz.Entity) ([]authz.Entity, error) {
	out, err := s.edges(ctx, rs, func(e authz.Entity) (string, []any) {
		return `(type = ? AND id = ?)`, []any{e.Type, e.ID}
	}, `parent_type, parent_id`)
	if err != nil {
		return nil, fmt.Errorf("authz/local: read parents: %w", err)
	}
	return out, nil
}

func (s *SQLRelations) Children(ctx context.Context, rs []authz.Entity) ([]authz.Entity, error) {
	out, err := s.edges(ctx, rs, func(e authz.Entity) (string, []any) {
		if e.ID == Any {
			return `(parent_type = ?)`, []any{e.Type}
		}
		return `(parent_type = ? AND parent_id = ?)`, []any{e.Type, e.ID}
	}, `type, id`)
	if err != nil {
		return nil, fmt.Errorf("authz/local: read children: %w", err)
	}
	return out, nil
}

func (s *SQLRelations) PutGrant(ctx context.Context, g Grant) error {
	if g.Created.IsZero() {
		g.Created = time.Now()
	}
	_, err := s.exec(ctx, s.DB.Rebind(`INSERT INTO scorix_grant (`+grantColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (subject_kind, subject_id, resource_type, resource_id, role) DO UPDATE SET expires_at = excluded.expires_at`),
		string(g.SubjectKind), g.SubjectID, g.ResourceType, g.ResourceID, g.Role, g.CreatedBy, g.Created.UnixMicro(), expiry(g.Expires))
	if err != nil {
		return fmt.Errorf("authz/local: put grant: %w", err)
	}
	return nil
}

// SweepExpired deletes the grants whose expiry is at or before now.
func (s *SQLRelations) SweepExpired(ctx context.Context, now time.Time) (int, error) {
	res, err := s.exec(ctx, s.DB.Rebind(`DELETE FROM scorix_grant WHERE expires_at <> 0 AND expires_at <= ?`), now.UnixMicro())
	if err != nil {
		return 0, fmt.Errorf("authz/local: sweep grants: %w", err)
	}
	n, err := res.RowsAffected()
	return int(n), err
}

func (s *SQLRelations) DeleteGrant(ctx context.Context, g Grant) error {
	_, err := s.exec(ctx, s.DB.Rebind(`DELETE FROM scorix_grant
WHERE subject_kind = ? AND subject_id = ? AND resource_type = ? AND resource_id = ? AND role = ?`),
		string(g.SubjectKind), g.SubjectID, g.ResourceType, g.ResourceID, g.Role)
	if err != nil {
		return fmt.Errorf("authz/local: delete grant: %w", err)
	}
	return nil
}

func (s *SQLRelations) ListGrants(ctx context.Context, q GrantQuery) ([]Grant, string, error) {
	after, err := q.after()
	if err != nil {
		return nil, "", err
	}
	where, args := []string{`1 = 1`}, []any{}
	for _, f := range []struct{ col, v string }{
		{"subject_kind", string(q.SubjectKind)}, {"subject_id", q.SubjectID}, {"resource_type", q.ResourceType},
		{"resource_id", q.ResourceID}, {"role", q.Role},
	} {
		if f.v != "" {
			where = append(where, f.col+` = ?`)
			args = append(args, f.v)
		}
	}
	if after != nil {
		where = append(where, `(subject_kind, subject_id, resource_type, resource_id, role) > (?, ?, ?, ?, ?)`)
		args = append(args, string(after.SubjectKind), after.SubjectID, after.ResourceType, after.ResourceID, after.Role)
	}
	limit := q.limit()
	args = append(args, limit+1)
	out, err := s.grants(ctx, strings.Join(where, ` AND `)+` ORDER BY subject_kind, subject_id, resource_type, resource_id, role LIMIT ?`, args...)
	if err != nil {
		return nil, "", fmt.Errorf("authz/local: list grants: %w", err)
	}
	if out == nil {
		out = []Grant{}
	}
	if len(out) > limit {
		out = out[:limit]
		return out, cursorOf(out[limit-1]), nil
	}
	return out, "", nil
}

func (s *SQLRelations) SetParent(ctx context.Context, child, parent authz.Entity) error {
	_, err := s.exec(ctx, s.DB.Rebind(`INSERT INTO scorix_resource_parent (type, id, parent_type, parent_id) VALUES (?, ?, ?, ?) ON CONFLICT DO NOTHING`),
		child.Type, child.ID, parent.Type, parent.ID)
	if err != nil {
		return fmt.Errorf("authz/local: set parent: %w", err)
	}
	return nil
}

func (s *SQLRelations) DeleteParent(ctx context.Context, child, parent authz.Entity) error {
	_, err := s.exec(ctx, s.DB.Rebind(`DELETE FROM scorix_resource_parent WHERE type = ? AND id = ? AND parent_type = ? AND parent_id = ?`),
		child.Type, child.ID, parent.Type, parent.ID)
	if err != nil {
		return fmt.Errorf("authz/local: delete parent: %w", err)
	}
	return nil
}
