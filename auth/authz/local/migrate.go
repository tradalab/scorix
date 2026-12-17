package local

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"

	"github.com/jmoiron/sqlx"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"

	"github.com/tradalab/scorix/observe"
)

//go:embed migrations
var migrations embed.FS

// VersionTable is where authz/local records its schema version, apart from identity's
// scorix_db_version and the app's goose_db_version.
const VersionTable = "scorix_authz_version"

const postgresLockID = 0x73636f72697a

var dialects = map[string]goose.Dialect{
	"sqlite":   goose.DialectSQLite3,
	"sqlite3":  goose.DialectSQLite3,
	"postgres": goose.DialectPostgres,
	"pgx":      goose.DialectPostgres,
}

// Migrate brings the grant and resource parent tables up to date, adopting the rows of an older
// identity/sqlstore.Migrate. dialect is "sqlite3", "postgres", "sqlite" or "pgx"; on Postgres,
// replicas starting together migrate once, the adoption included.
func Migrate(ctx context.Context, db *sqlx.DB, dialect string) error {
	d, ok := dialects[dialect]
	if !ok {
		return fmt.Errorf("authz/local: migrate: dialect %q is not sqlite3 or postgres", dialect)
	}
	fsys, err := fs.Sub(migrations, "migrations/"+string(d))
	if err != nil {
		return fmt.Errorf("authz/local: migrate: %w", err)
	}
	opts := []goose.ProviderOption{
		goose.WithDisableGlobalRegistry(true),
		goose.WithTableName(VersionTable),
		goose.WithSlog(observe.Log(ctx)),
	}
	if d == goose.DialectPostgres {
		locker, err := lock.NewPostgresSessionLocker(lock.WithLockID(postgresLockID))
		if err != nil {
			return fmt.Errorf("authz/local: migrate: %w", err)
		}
		opts = append(opts, goose.WithSessionLocker(adoptingLocker{locker}))
	} else if err := adoptExpiry(ctx, db, d); err != nil {
		return fmt.Errorf("authz/local: migrate: adopt scorix_grant: %w", err)
	}
	p, err := goose.NewProvider(d, db.DB, fsys, opts...)
	if err != nil {
		return fmt.Errorf("authz/local: migrate: %w", err)
	}
	if _, err := p.Up(ctx); err != nil {
		return fmt.Errorf("authz/local: migrate: %w", err)
	}
	return nil
}

type adoptingLocker struct{ lock.SessionLocker }

func (l adoptingLocker) SessionLock(ctx context.Context, conn *sql.Conn) error {
	if err := l.SessionLocker.SessionLock(ctx, conn); err != nil {
		return err
	}
	if err := adoptExpiry(ctx, conn, goose.DialectPostgres); err != nil {
		return errors.Join(fmt.Errorf("adopt scorix_grant: %w", err), l.SessionUnlock(context.WithoutCancel(ctx), conn))
	}
	return nil
}

type execQuerier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func adoptExpiry(ctx context.Context, db execQuerier, d goose.Dialect) error {
	var tables, columns int
	tableQ := `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'scorix_grant'`
	columnQ := `SELECT count(*) FROM pragma_table_info('scorix_grant') WHERE name = 'expires_at'`
	add := `ALTER TABLE scorix_grant ADD COLUMN expires_at INTEGER NOT NULL DEFAULT 0`
	if d == goose.DialectPostgres {
		tableQ = `SELECT count(*) FROM information_schema.tables WHERE table_schema = current_schema() AND table_name = 'scorix_grant'`
		columnQ = `SELECT count(*) FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = 'scorix_grant' AND column_name = 'expires_at'`
		add = `ALTER TABLE scorix_grant ADD COLUMN IF NOT EXISTS expires_at BIGINT NOT NULL DEFAULT 0`
	}
	if err := db.QueryRowContext(ctx, tableQ).Scan(&tables); err != nil || tables == 0 {
		return err
	}
	if err := db.QueryRowContext(ctx, columnQ).Scan(&columns); err != nil || columns > 0 {
		return err
	}
	_, err := db.ExecContext(ctx, add)
	return err
}
