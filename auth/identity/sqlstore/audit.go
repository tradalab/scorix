package sqlstore

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/tradalab/scorix/auth/identity"
)

// Audit is an identity.AuditStore on db, run through Migrate first.
type Audit struct {
	DB *sqlx.DB
}

// NewAudit is Audit on db.
func NewAudit(db *sqlx.DB) *Audit { return &Audit{DB: db} }

var _ identity.AuditStore = (*Audit)(nil)

const auditColumns = `id, at, actor_kind, actor_id, act, via, procedure, resource_type, resource_id, decision, engine, mode, duration_ms, error_code, request,
 actor_login, actor_name, client_ip, user_agent, credential, target_kind, target_id, target_login`

func (s *Audit) Append(ctx context.Context, r identity.AuditRecord) error {
	act := r.Act
	if act == nil {
		act = []string{}
	}
	raw, err := json.Marshal(act)
	if err != nil {
		return err
	}
	_, err = onDB(ctx, s.DB).ExecContext(ctx, s.DB.Rebind(`INSERT INTO scorix_audit (`+auditColumns+`)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`),
		r.ID, micro(r.At), r.ActorKind, r.ActorID, string(raw), r.Via, r.Procedure, r.ResourceType, r.ResourceID,
		r.Decision, r.Engine, r.Mode, r.DurationMS, r.ErrorCode, r.Request, r.ActorLogin, r.ActorName,
		r.ClientIP, r.UserAgent, r.Credential, r.TargetKind, r.TargetID, r.TargetLogin)
	if err != nil {
		return fmt.Errorf("sqlstore: append audit: %w", err)
	}
	return nil
}

func (s *Audit) List(ctx context.Context, q identity.AuditQuery) ([]identity.AuditRecord, string, error) {
	pos, paged, err := q.After()
	if err != nil {
		return nil, "", err
	}
	var (
		where []string
		args  []any
	)
	for _, f := range []struct{ col, v string }{
		{"actor_kind", q.ActorKind}, {"actor_id", q.ActorID}, {"procedure", q.Procedure},
		{"decision", q.Decision},
		{"resource_type", q.ResourceType}, {"resource_id", q.ResourceID}, {"client_ip", q.ClientIP},
		{"credential", q.Credential}, {"target_kind", q.TargetKind}, {"target_id", q.TargetID},
	} {
		if f.v != "" {
			where = append(where, f.col+` = ?`)
			args = append(args, f.v)
		}
	}
	switch {
	case q.ActorLogin != "" && q.ActorLoginID != "":
		where = append(where, `(actor_login = ? OR actor_id = ?)`)
		args = append(args, q.ActorLogin, q.ActorLoginID)
	case q.ActorLogin != "":
		where = append(where, `actor_login = ?`)
		args = append(args, q.ActorLogin)
	}
	switch {
	case q.TargetLogin != "" && q.TargetLoginID != "":
		where = append(where, `(target_login = ? OR target_id = ?)`)
		args = append(args, q.TargetLogin, q.TargetLoginID)
	case q.TargetLogin != "":
		where = append(where, `target_login = ?`)
		args = append(args, q.TargetLogin)
	}
	if !q.Since.IsZero() {
		where = append(where, `at >= ?`)
		args = append(args, micro(q.Since))
	}
	if !q.Until.IsZero() {
		where = append(where, `at < ?`)
		args = append(args, micro(q.Until))
	}
	if paged {
		at := micro(pos.At)
		where = append(where, `(at < ? OR (at = ? AND id < ?))`)
		args = append(args, at, at, pos.ID)
	}
	query := `SELECT ` + auditColumns + ` FROM scorix_audit`
	if len(where) > 0 {
		query += ` WHERE ` + strings.Join(where, ` AND `)
	}
	limit := q.PageLimit()
	args = append(args, limit+1)
	rows, err := onDB(ctx, s.DB).QueryContext(ctx, s.DB.Rebind(query+` ORDER BY at DESC, id DESC LIMIT ?`), args...)
	if err != nil {
		return nil, "", fmt.Errorf("sqlstore: list audit: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []identity.AuditRecord{}
	for rows.Next() {
		var (
			r   identity.AuditRecord
			at  int64
			act string
		)
		if err := rows.Scan(&r.ID, &at, &r.ActorKind, &r.ActorID, &act, &r.Via, &r.Procedure, &r.ResourceType, &r.ResourceID,
			&r.Decision, &r.Engine, &r.Mode, &r.DurationMS, &r.ErrorCode, &r.Request, &r.ActorLogin, &r.ActorName,
			&r.ClientIP, &r.UserAgent, &r.Credential, &r.TargetKind, &r.TargetID, &r.TargetLogin); err != nil {
			return nil, "", fmt.Errorf("sqlstore: list audit: %w", err)
		}
		if err := json.Unmarshal([]byte(act), &r.Act); err != nil {
			return nil, "", fmt.Errorf("sqlstore: audit act: %w", err)
		}
		if len(r.Act) == 0 {
			r.Act = nil
		}
		r.At = time.UnixMicro(at)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("sqlstore: list audit: %w", err)
	}
	if len(out) <= limit {
		return out, "", nil
	}
	out = out[:limit]
	return out, identity.AuditCursor(out[limit-1]), nil
}

func (s *Audit) Sweep(ctx context.Context, before time.Time) (int, error) {
	res, err := onDB(ctx, s.DB).ExecContext(ctx, s.DB.Rebind(`DELETE FROM scorix_audit WHERE at < ?`), micro(before))
	if err != nil {
		return 0, fmt.Errorf("sqlstore: sweep audit: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("sqlstore: sweep audit: %w", err)
	}
	return int(n), nil
}
