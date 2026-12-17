package sqlstore

import (
	"context"
	"embed"
	"fmt"
	"io/fs"

	"github.com/jmoiron/sqlx"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"

	"github.com/tradalab/scorix/observe"
)

//go:embed migrations
var migrationFiles embed.FS

// VersionTable is where scorix records its own schema version, apart from the app's goose_db_version.
const VersionTable = "scorix_db_version"

const postgresLockID = 0x73636f726978

var dialects = map[string]goose.Dialect{
	"sqlite":   goose.DialectSQLite3,
	"sqlite3":  goose.DialectSQLite3,
	"postgres": goose.DialectPostgres,
	"pgx":      goose.DialectPostgres,
}

// Migrate brings scorix's tables in db up to date. dialect is "sqlite3" or "postgres", or the
// driver name "sqlite" or "pgx". On Postgres replicas starting together migrate once.
func Migrate(ctx context.Context, db *sqlx.DB, dialect string) error {
	p, err := migrations(ctx, db, dialect)
	if err != nil {
		return err
	}
	if _, err := p.Up(ctx); err != nil {
		return fmt.Errorf("sqlstore: migrate: %w", err)
	}
	return nil
}

func migrations(ctx context.Context, db *sqlx.DB, dialect string) (*goose.Provider, error) {
	d, ok := dialects[dialect]
	if !ok {
		return nil, fmt.Errorf("sqlstore: migrate: dialect %q is not sqlite3 or postgres", dialect)
	}
	fsys, err := fs.Sub(migrationFiles, "migrations/"+string(d))
	if err != nil {
		return nil, fmt.Errorf("sqlstore: migrate: %w", err)
	}
	opts := []goose.ProviderOption{
		goose.WithDisableGlobalRegistry(true),
		goose.WithTableName(VersionTable),
		goose.WithSlog(observe.Log(ctx)),
	}
	if d == goose.DialectPostgres {
		locker, err := lock.NewPostgresSessionLocker(lock.WithLockID(postgresLockID))
		if err != nil {
			return nil, fmt.Errorf("sqlstore: migrate: %w", err)
		}
		opts = append(opts, goose.WithSessionLocker(locker))
	}
	p, err := goose.NewProvider(d, db.DB, fsys, opts...)
	if err != nil {
		return nil, fmt.Errorf("sqlstore: migrate: %w", err)
	}
	return p, nil
}
