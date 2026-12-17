package sqlstore

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/kernel"
)

// Outbox is an identity.Outbox on the scorix_outbox table of db, run through Migrate first. On
// Postgres a claim skips rows another replica holds locked, so each entry goes to one replica.
type Outbox struct {
	DB  *sqlx.DB
	Now func() time.Time
}

// NewOutbox is Outbox on db.
func NewOutbox(db *sqlx.DB) *Outbox { return &Outbox{DB: db} }

var _ identity.Outbox = (*Outbox)(nil)

type storedEvent struct {
	Type      string         `json:"type"`
	ActorKind string         `json:"actor_kind,omitempty"`
	ActorID   string         `json:"actor_id,omitempty"`
	User      string         `json:"user,omitempty"`
	At        time.Time      `json:"at"`
	Data      map[string]any `json:"data,omitempty"`
}

func encodeEvent(e identity.Event) (string, error) {
	raw, err := json.Marshal(storedEvent{Type: e.Type, ActorKind: string(e.Actor.Kind), ActorID: e.Actor.ID, User: e.User, At: e.At, Data: e.Data})
	return string(raw), err
}

func decodeEvent(raw string) (identity.Event, error) {
	var s storedEvent
	d := json.NewDecoder(bytes.NewReader([]byte(raw)))
	d.UseNumber()
	if err := d.Decode(&s); err != nil {
		return identity.Event{}, err
	}
	return identity.Event{Type: s.Type, Actor: kernel.Principal{Kind: kernel.Kind(s.ActorKind), ID: s.ActorID}, User: s.User, At: s.At, Data: s.Data}, nil
}

func (s *Outbox) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Outbox) Add(ctx context.Context, sink string, e identity.Event) error {
	raw, err := encodeEvent(e)
	if err != nil {
		return fmt.Errorf("sqlstore: outbox: %w", err)
	}
	now := s.now().UnixMicro()
	_, err = onDB(ctx, s.DB).ExecContext(ctx, s.DB.Rebind(`INSERT INTO scorix_outbox (delivery_id, sink, event, next_at, created) VALUES (?, ?, ?, ?, ?)`),
		identity.NewDeliveryID(), sink, raw, now, now)
	return err
}

func (s *Outbox) Claim(ctx context.Context, now time.Time, lease time.Duration, limit int) ([]identity.OutboxEntry, error) {
	lock := ""
	if sqlx.BindType(s.DB.DriverName()) == sqlx.DOLLAR {
		lock = ` FOR UPDATE SKIP LOCKED`
	}
	at := now.UnixMicro()
	rows, err := onDB(ctx, s.DB).QueryContext(ctx, s.DB.Rebind(`UPDATE scorix_outbox SET lease_until = ?
WHERE id IN (SELECT id FROM scorix_outbox WHERE dead = 0 AND next_at <= ? AND lease_until <= ? ORDER BY id LIMIT ?`+lock+`)
RETURNING id, delivery_id, sink, event, attempts, next_at, last_error`), now.Add(lease).UnixMicro(), at, at, limit)
	if err != nil {
		return nil, fmt.Errorf("sqlstore: outbox: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []identity.OutboxEntry
	for rows.Next() {
		var (
			e    identity.OutboxEntry
			raw  string
			next int64
		)
		if err := rows.Scan(&e.ID, &e.DeliveryID, &e.Sink, &raw, &e.Attempts, &next, &e.LastError); err != nil {
			return nil, err
		}
		if e.Event, err = decodeEvent(raw); err != nil {
			return nil, fmt.Errorf("sqlstore: outbox row %d: %w", e.ID, err)
		}
		e.NextAt = time.UnixMicro(next)
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (s *Outbox) Delivered(ctx context.Context, id int64) error {
	_, err := onDB(ctx, s.DB).ExecContext(ctx, s.DB.Rebind(`DELETE FROM scorix_outbox WHERE id = ?`), id)
	return err
}

func (s *Outbox) Retry(ctx context.Context, id int64, next time.Time, lastErr string) error {
	dead, at := 0, int64(0)
	if next.IsZero() {
		dead = 1
	} else {
		at = next.UnixMicro()
	}
	_, err := onDB(ctx, s.DB).ExecContext(ctx, s.DB.Rebind(`UPDATE scorix_outbox SET attempts = attempts + 1, next_at = ?, lease_until = 0, last_error = ?, dead = ? WHERE id = ?`),
		at, lastErr, dead, id)
	return err
}

// Backlog is how many entries wait for delivery and how many were given up.
func (s *Outbox) Backlog(ctx context.Context) (waiting, dead int, err error) {
	err = onDB(ctx, s.DB).QueryRowContext(ctx, `SELECT COALESCE(SUM(CASE WHEN dead = 0 THEN 1 ELSE 0 END), 0), COALESCE(SUM(dead), 0) FROM scorix_outbox`).
		Scan(&waiting, &dead)
	if err != nil {
		return 0, 0, fmt.Errorf("sqlstore: outbox backlog: %w", err)
	}
	return waiting, dead, nil
}
