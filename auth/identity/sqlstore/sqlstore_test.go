package sqlstore_test

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/jmoiron/sqlx"
	_ "modernc.org/sqlite"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/identitytest"
	"github.com/tradalab/scorix/auth/identity/sqlstore"
	"github.com/tradalab/scorix/auth/internal/dbtest"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/secrets"
)

func seal(t *testing.T) *secrets.Store {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	s, err := secrets.NewWithKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func connect(t *testing.T, driver, dsn string) *sqlx.DB {
	t.Helper()
	if driver == "sqlite" {
		dsn = dbtest.SQLite(dsn)
	}
	db, err := sqlx.Connect(driver, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func postgresDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("SCORIX_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set SCORIX_TEST_POSTGRES_DSN to run against Postgres")
	}
	return dbtest.Postgres(t, dsn)
}

func dump(t *testing.T, s identity.SessionStore) string {
	t.Helper()
	db := s.(*sqlstore.Store).DB
	rows, err := db.Queryx(`SELECT * FROM scorix_session`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var b strings.Builder
	for rows.Next() {
		row := map[string]any{}
		if err := rows.MapScan(row); err != nil {
			t.Fatal(err)
		}
		for k, v := range row {
			if raw, ok := v.([]byte); ok {
				v = string(raw)
			}
			fmt.Fprintf(&b, "%s=%v\n", k, v)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func sqliteBackend(t *testing.T) func() identity.SessionStore {
	path := filepath.Join(t.TempDir(), "app.dat") + "?_pragma=busy_timeout(5000)"
	key := seal(t)
	first := connect(t, "sqlite", path)
	if err := sqlstore.Migrate(context.Background(), first, "sqlite"); err != nil {
		t.Fatal(err)
	}
	opened := 0
	return func() identity.SessionStore {
		opened++
		if opened == 1 {
			return sqlstore.New(first, key)
		}
		return sqlstore.New(connect(t, "sqlite", path), key)
	}
}

func TestSQLiteStore(t *testing.T) {
	identitytest.Run(t, identitytest.Backend{New: sqliteBackend, Durable: true, Dump: dump})
}

func TestPostgresStore(t *testing.T) {
	dsn := os.Getenv("SCORIX_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set SCORIX_TEST_POSTGRES_DSN to run against Postgres")
	}
	identitytest.Run(t, identitytest.Backend{
		New: func(t *testing.T) func() identity.SessionStore {
			key := seal(t)
			dsn := dbtest.Postgres(t, dsn)
			first := connect(t, "pgx", dsn)
			if err := sqlstore.Migrate(context.Background(), first, "postgres"); err != nil {
				t.Fatal(err)
			}
			opened := 0
			return func() identity.SessionStore {
				opened++
				if opened == 1 {
					return sqlstore.New(first, key)
				}
				return sqlstore.New(connect(t, "pgx", dsn), key)
			}
		},
		Durable: true,
		Dump:    dump,
	})
}

func TestTheIDTokenIsSealedAtRest(t *testing.T) {
	open := sqliteBackend(t)
	s := open()
	ss := &identity.Sessions{Store: s}
	if _, err := ss.Start(context.Background(), identity.Session{Principal: kernel.Principal{Kind: kernel.User, ID: "ana"}, IDToken: "eyJhbGciOi.payload.sig"}); err != nil {
		t.Fatal(err)
	}
	got := dump(t, s)
	if strings.Contains(got, "eyJhbGciOi") || !strings.Contains(got, "id_token=scorix:v1:") {
		t.Fatalf("id_token is not sealed in the table:\n%s", got)
	}
}

func TestScorixMigrationsLeaveTheAppVersionTableAlone(t *testing.T) {
	db := connect(t, "sqlite", filepath.Join(t.TempDir(), "app.dat"))
	ctx := context.Background()
	for range 2 {
		if err := sqlstore.Migrate(ctx, db, "sqlite3"); err != nil {
			t.Fatal(err)
		}
	}
	var tables []string
	if err := db.Select(&tables, `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite\_%' ESCAPE '\' ORDER BY name`); err != nil {
		t.Fatal(err)
	}
	for _, name := range tables {
		if !strings.HasPrefix(name, "scorix_") {
			t.Fatalf("tables = %v, want only scorix_ tables", tables)
		}
	}
	if !slices.Contains(tables, "scorix_db_version") || !slices.Contains(tables, "scorix_session") {
		t.Fatalf("tables = %v, want scorix_db_version and scorix_session among them", tables)
	}
	if err := sqlstore.Migrate(ctx, db, "mysql"); err == nil {
		t.Fatal("Migrate took a dialect it has no migrations for")
	}
}
