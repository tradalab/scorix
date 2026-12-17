package sqlstore

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"hash/fnv"
	"sync"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/tradalab/scorix/auth/identity"
)

var (
	_ identity.ThrottleHolder = (*Users)(nil)
	_ identity.JobClaimer     = (*Users)(nil)
	_ identity.BusOpener      = (*Users)(nil)
	_ identity.JobClaimer     = (*Store)(nil)
	_ identity.BusOpener      = (*Store)(nil)

	_ identity.SessionRestamper = (*Store)(nil)
)

const unlockTimeout = 5 * time.Second

func advisoryKey(scope, name string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(scope))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(name))
	return int64(h.Sum64())
}

func isPostgres(db *sqlx.DB) bool { return db.DriverName() == "pgx" || db.DriverName() == "postgres" }

func (s *Users) postgres() bool { return isPostgres(s.DB) }

// ClaimJob is true when no replica sharing the database started job name after now minus
// every; a conditional UPDATE of scorix_job_run makes the claim atomic on SQLite and Postgres.
func (s *Users) ClaimJob(ctx context.Context, name string, now time.Time, every time.Duration) (bool, error) {
	return claimJob(ctx, s.DB, name, now, every)
}

// OpenBus is a PGBus on Postgres and nil on SQLite, where one process needs no bus.
func (s *Users) OpenBus(ctx context.Context) (identity.Bus, func(), error) { return openBus(ctx, s.DB) }

func (s *Store) ClaimJob(ctx context.Context, name string, now time.Time, every time.Duration) (bool, error) {
	return claimJob(ctx, s.DB, name, now, every)
}

func (s *Store) OpenBus(ctx context.Context) (identity.Bus, func(), error) { return openBus(ctx, s.DB) }

func discard(conn *sql.Conn) {
	_ = conn.Raw(func(any) error { return driver.ErrBadConn })
	_ = conn.Close()
}

func unlocker(conn *sql.Conn, key int64) func() {
	return sync.OnceFunc(func() {
		ctx, cancel := context.WithTimeout(context.Background(), unlockTimeout)
		defer cancel()
		var released bool
		if err := conn.QueryRowContext(ctx, `SELECT pg_advisory_unlock($1)`, key).Scan(&released); err != nil || !released {
			discard(conn)
			return
		}
		_ = conn.Close()
	})
}

// HoldThrottle takes a Postgres advisory lock on key, held by one pooled connection until
// release, so replicas settle one attempt on key at a time; on SQLite it holds nothing. At most a
// third of the pool is held at once, so it needs SetMaxOpenConns of 3 or more, or none.
func (s *Users) HoldThrottle(ctx context.Context, key string) (release func(), err error) {
	if !s.postgres() {
		return func() {}, nil
	}
	s.holdsOnce.Do(func() { s.holds = make(chan struct{}, maxHolds(s.DB.Stats().MaxOpenConnections)) })
	select {
	case s.holds <- struct{}{}:
	case <-ctx.Done():
		return nil, fmt.Errorf("sqlstore: hold throttle: %w", ctx.Err())
	}
	free := func() { <-s.holds }
	conn, err := s.DB.Conn(ctx)
	if err != nil {
		free()
		return nil, fmt.Errorf("sqlstore: hold throttle: %w", err)
	}
	id := advisoryKey("scorix_throttle", key)
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, id); err != nil {
		discard(conn)
		free()
		return nil, fmt.Errorf("sqlstore: hold throttle: %w", err)
	}
	unlock := unlocker(conn, id)
	return sync.OnceFunc(func() {
		unlock()
		free()
	}), nil
}

func maxHolds(pool int) int {
	if pool <= 0 {
		return 8
	}
	return max(1, min(8, pool/3))
}

func claimJob(ctx context.Context, db *sqlx.DB, name string, now time.Time, every time.Duration) (bool, error) {
	if _, err := db.ExecContext(ctx, db.Rebind(`INSERT INTO scorix_job_run (name, last_run) VALUES (?, 0) ON CONFLICT (name) DO NOTHING`), name); err != nil {
		return false, fmt.Errorf("sqlstore: job %s: %w", name, err)
	}
	res, err := db.ExecContext(ctx, db.Rebind(`UPDATE scorix_job_run SET last_run = ? WHERE name = ? AND last_run <= ?`),
		micro(now), name, micro(now.Add(-every)))
	if err != nil {
		return false, fmt.Errorf("sqlstore: job %s: %w", name, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("sqlstore: job %s: %w", name, err)
	}
	return n == 1, nil
}

func openBus(ctx context.Context, db *sqlx.DB) (identity.Bus, func(), error) {
	if !isPostgres(db) {
		return nil, func() {}, nil
	}
	b, err := NewPGBus(ctx, db)
	if err != nil {
		return nil, nil, err
	}
	return b, b.Close, nil
}
