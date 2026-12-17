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

// Notices is an identity.NoticeStore on db, run through Migrate first.
type Notices struct {
	DB *sqlx.DB
}

// NewNotices is Notices on db.
func NewNotices(db *sqlx.DB) *Notices { return &Notices{DB: db} }

var _ identity.NoticeStore = (*Notices)(nil)

func (s *Notices) AddNotice(ctx context.Context, n identity.Notice) (bool, error) {
	data := n.Data
	if data == nil {
		data = map[string]string{}
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return false, err
	}
	res, err := onDB(ctx, s.DB).ExecContext(ctx, s.DB.Rebind(`INSERT INTO scorix_notice (id, user_id, kind, data, dedup, created, read_at)
VALUES (?, ?, ?, ?, ?, ?, 0) ON CONFLICT DO NOTHING`), n.ID, n.UserID, n.Kind, string(raw), n.Dedup, micro(n.Created))
	if err != nil {
		return false, fmt.Errorf("sqlstore: add notice: %w", err)
	}
	added, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("sqlstore: add notice: %w", err)
	}
	return added > 0, nil
}

func (s *Notices) UnreadNotices(ctx context.Context, userID string) (int, error) {
	var n int
	if err := onDB(ctx, s.DB).QueryRowContext(ctx, s.DB.Rebind(`SELECT COUNT(*) FROM scorix_notice WHERE user_id = ? AND read_at = 0`), userID).Scan(&n); err != nil {
		return 0, fmt.Errorf("sqlstore: count unread notices: %w", err)
	}
	return n, nil
}

func (s *Notices) Notices(ctx context.Context, q identity.NoticeQuery) ([]identity.Notice, string, error) {
	pos, paged, err := q.After()
	if err != nil {
		return nil, "", err
	}
	where, args := []string{`user_id = ?`}, []any{q.UserID}
	if q.Unread {
		where = append(where, `read_at = 0`)
	}
	if paged {
		at := micro(pos.At)
		where = append(where, `(created < ? OR (created = ? AND id < ?))`)
		args = append(args, at, at, pos.ID)
	}
	limit := q.PageLimit()
	args = append(args, limit+1)
	rows, err := onDB(ctx, s.DB).QueryContext(ctx, s.DB.Rebind(`SELECT id, user_id, kind, data, dedup, created, read_at FROM scorix_notice WHERE `+
		strings.Join(where, ` AND `)+` ORDER BY created DESC, id DESC LIMIT ?`), args...)
	if err != nil {
		return nil, "", fmt.Errorf("sqlstore: list notices: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []identity.Notice{}
	for rows.Next() {
		var (
			n             identity.Notice
			data          string
			created, read int64
		)
		if err := rows.Scan(&n.ID, &n.UserID, &n.Kind, &data, &n.Dedup, &created, &read); err != nil {
			return nil, "", fmt.Errorf("sqlstore: list notices: %w", err)
		}
		if err := json.Unmarshal([]byte(data), &n.Data); err != nil {
			return nil, "", fmt.Errorf("sqlstore: notice data: %w", err)
		}
		n.Created, n.Read = time.UnixMicro(created), fromMicro(read)
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("sqlstore: list notices: %w", err)
	}
	if len(out) <= limit {
		return out, "", nil
	}
	out = out[:limit]
	return out, identity.NoticeCursor(out[limit-1]), nil
}

func (s *Notices) ReadNotices(ctx context.Context, userID string, ids []string, at time.Time) (int, error) {
	query, args := `UPDATE scorix_notice SET read_at = ? WHERE user_id = ? AND read_at = 0`, []any{micro(at), userID}
	if len(ids) > 0 {
		query += ` AND id IN (?` + strings.Repeat(`, ?`, len(ids)-1) + `)`
		for _, id := range ids {
			args = append(args, id)
		}
	}
	res, err := onDB(ctx, s.DB).ExecContext(ctx, s.DB.Rebind(query), args...)
	if err != nil {
		return 0, fmt.Errorf("sqlstore: read notices: %w", err)
	}
	n, err := res.RowsAffected()
	return int(n), err
}

func (s *Notices) DeleteNotices(ctx context.Context, userID string) (int, error) {
	res, err := onDB(ctx, s.DB).ExecContext(ctx, s.DB.Rebind(`DELETE FROM scorix_notice WHERE user_id = ?`), userID)
	if err != nil {
		return 0, fmt.Errorf("sqlstore: delete notices: %w", err)
	}
	n, err := res.RowsAffected()
	return int(n), err
}

func (s *Notices) SweepNotices(ctx context.Context, before time.Time) (int, error) {
	res, err := onDB(ctx, s.DB).ExecContext(ctx, s.DB.Rebind(`DELETE FROM scorix_notice WHERE created < ?`), micro(before))
	if err != nil {
		return 0, fmt.Errorf("sqlstore: sweep notices: %w", err)
	}
	n, err := res.RowsAffected()
	return int(n), err
}
