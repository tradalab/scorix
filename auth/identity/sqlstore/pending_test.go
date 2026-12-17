package sqlstore_test

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/identitytest"
	"github.com/tradalab/scorix/auth/identity/sqlstore"
	"github.com/tradalab/scorix/auth/internal/dbtest"
)

func pendingBackend(open func(t *testing.T) (*sqlx.DB, func() *sqlx.DB)) identitytest.PendingBackend {
	var db *sqlx.DB
	return identitytest.PendingBackend{
		New: func(t *testing.T) (identity.PendingStore, func() identity.PendingStore) {
			first, again := open(t)
			db = first
			return sqlstore.NewPending(first, nil), func() identity.PendingStore { return sqlstore.NewPending(again(), nil) }
		},
		Bulk: func(t *testing.T, kind string, n int, expires time.Time) {
			tx := db.MustBegin()
			for i := range n {
				if _, err := tx.Exec(tx.Rebind(`INSERT INTO scorix_pending (kind, id, ip, value, attempts, expires_at) VALUES (?, ?, '', 'x', 0, ?)`),
					kind, "bulk"+strconv.Itoa(i), expires.Add(time.Duration(i)*time.Millisecond).UnixMicro()); err != nil {
					t.Fatal(err)
				}
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
		},
	}
}

func TestSQLitePending(t *testing.T) {
	identitytest.RunPending(t, pendingBackend(func(t *testing.T) (*sqlx.DB, func() *sqlx.DB) {
		path := filepath.Join(t.TempDir(), "app.dat") + "?_pragma=busy_timeout(5000)"
		db := connect(t, "sqlite", path)
		if err := sqlstore.Migrate(context.Background(), db, "sqlite"); err != nil {
			t.Fatal(err)
		}
		return db, func() *sqlx.DB { return connect(t, "sqlite", path) }
	}))
}

func TestPostgresPending(t *testing.T) {
	dsn := os.Getenv("SCORIX_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set SCORIX_TEST_POSTGRES_DSN to run against Postgres")
	}
	identitytest.RunPending(t, pendingBackend(func(t *testing.T) (*sqlx.DB, func() *sqlx.DB) {
		dsn := dbtest.Postgres(t, dsn)
		db := connect(t, "pgx", dsn)
		if err := sqlstore.Migrate(context.Background(), db, "postgres"); err != nil {
			t.Fatal(err)
		}
		return db, func() *sqlx.DB { return connect(t, "pgx", dsn) }
	}))
}

func TestAPendingStepIsSealedAtRest(t *testing.T) {
	ctx := context.Background()
	db := connect(t, "sqlite", filepath.Join(t.TempDir(), "app.dat"))
	if err := sqlstore.Migrate(ctx, db, "sqlite"); err != nil {
		t.Fatal(err)
	}
	s := sqlstore.NewPending(db, seal(t))
	now := time.Now()
	if err := s.Put(ctx, identity.Pending{Kind: "enroll", Key: "k", Value: []byte(`{"secret":"JBSWY3DPEHPK3PXP"}`), Expires: now.Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	var raw string
	if err := db.Get(&raw, `SELECT value FROM scorix_pending WHERE kind = 'enroll' AND id = 'k'`); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(raw, "JBSWY3DPEHPK3PXP") || raw == "" {
		t.Fatalf("the value is stored as %q", raw)
	}
	got, err := s.Take(ctx, "enroll", "k", now)
	if err != nil || string(got.Value) != `{"secret":"JBSWY3DPEHPK3PXP"}` {
		t.Fatalf("got %q, %v", got.Value, err)
	}
}

func TestWithoutASealAPendingSecretIsStillSealedAtRest(t *testing.T) {
	ctx := context.Background()
	db := connect(t, "sqlite", filepath.Join(t.TempDir(), "app.dat"))
	if err := sqlstore.Migrate(ctx, db, "sqlite"); err != nil {
		t.Fatal(err)
	}
	s := sqlstore.NewPending(db, nil)
	now := time.Now()
	if err := s.Put(ctx, identity.Pending{Kind: "mfa.own", Key: "ana", Value: []byte(`"JBSWY3DPEHPK3PXP"`), Expires: now.Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	var raw string
	if err := db.Get(&raw, `SELECT value FROM scorix_pending WHERE kind = 'mfa.own' AND id = 'ana'`); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(raw, "JBSWY3DPEHPK3PXP") {
		t.Fatalf("a TOTP secret being enrolled lies in the table as %q", raw)
	}
	got, err := sqlstore.NewPending(db, nil).Get(ctx, "mfa.own", "ana", now)
	if err != nil || string(got.Value) != `"JBSWY3DPEHPK3PXP"` {
		t.Fatalf("read back in this process: %q, %v", got.Value, err)
	}
}
