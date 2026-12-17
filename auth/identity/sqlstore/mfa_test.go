package sqlstore_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jmoiron/sqlx"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/identitytest"
	"github.com/tradalab/scorix/auth/identity/sqlstore"
	"github.com/tradalab/scorix/auth/internal/dbtest"
)

type migrated struct {
	name   string
	open   func(t *testing.T) *sqlx.DB
	enable func(t *testing.T)
}

func migratedBackends() []migrated {
	return []migrated{
		{name: "SQLite", open: func(t *testing.T) *sqlx.DB {
			db := connect(t, "sqlite", filepath.Join(t.TempDir(), "app.dat")+"?_pragma=busy_timeout(5000)")
			if err := sqlstore.Migrate(context.Background(), db, "sqlite"); err != nil {
				t.Fatal(err)
			}
			return db
		}},
		{name: "Postgres", enable: func(t *testing.T) {
			if os.Getenv("SCORIX_TEST_POSTGRES_DSN") == "" {
				t.Skip("set SCORIX_TEST_POSTGRES_DSN to run against Postgres")
			}
		}, open: func(t *testing.T) *sqlx.DB {
			db := connect(t, "pgx", dbtest.Postgres(t, os.Getenv("SCORIX_TEST_POSTGRES_DSN")))
			if err := sqlstore.Migrate(context.Background(), db, "postgres"); err != nil {
				t.Fatal(err)
			}
			return db
		}},
	}
}

func eachBackend(t *testing.T, test func(t *testing.T, open func(t *testing.T) *sqlx.DB)) {
	for _, b := range migratedBackends() {
		t.Run(b.name, func(t *testing.T) {
			if b.enable != nil {
				b.enable(t)
			}
			test(t, b.open)
		})
	}
}

func TestSQLMFA(t *testing.T) {
	eachBackend(t, func(t *testing.T, open func(t *testing.T) *sqlx.DB) {
		identitytest.RunMFA(t, identitytest.MFABackend{New: func(t *testing.T) identity.MFAStore { return sqlstore.NewMFA(open(t), seal(t)) }})
	})
}

func TestSQLMFAWithoutASealKey(t *testing.T) {
	eachBackend(t, func(t *testing.T, open func(t *testing.T) *sqlx.DB) {
		identitytest.RunMFA(t, identitytest.MFABackend{New: func(t *testing.T) identity.MFAStore { return sqlstore.NewMFA(open(t), nil) }})
	})
}

func TestTheFactorSecretIsSealedAtRest(t *testing.T) {
	db := migratedBackends()[0].open(t)
	s := sqlstore.NewMFA(db, seal(t))
	secret := []byte("12345678901234567890")
	if err := s.PutFactor(context.Background(), identity.Factor{UserID: "ana", Kind: identity.FactorTOTP, Secret: secret}); err != nil {
		t.Fatal(err)
	}
	var stored string
	if err := db.Get(&stored, `SELECT secret FROM scorix_mfa WHERE user_id = 'ana'`); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(stored, "scorix:v1:") || strings.Contains(stored, "MTIzNDU2Nzg5MDEyMzQ1Njc4OTA") {
		t.Fatalf("secret column = %q, want it sealed", stored)
	}
	if _, err := sqlstore.NewMFA(db, seal(t)).Factor(context.Background(), "ana", identity.FactorTOTP); err == nil {
		t.Fatal("a store with another key opened the secret")
	}
}

func TestSQLTokens(t *testing.T) {
	eachBackend(t, func(t *testing.T, open func(t *testing.T) *sqlx.DB) {
		identitytest.RunTokens(t, identitytest.TokensBackend{New: func(t *testing.T) identity.TokenStore { return sqlstore.NewTokens(open(t)) }})
	})
}

func TestSQLAudit(t *testing.T) {
	eachBackend(t, func(t *testing.T, open func(t *testing.T) *sqlx.DB) {
		identitytest.RunAudit(t, identitytest.AuditBackend{New: func(t *testing.T) identity.AuditStore { return sqlstore.NewAudit(open(t)) }})
	})
}

func TestSQLNotices(t *testing.T) {
	eachBackend(t, func(t *testing.T, open func(t *testing.T) *sqlx.DB) {
		identitytest.RunNotices(t, identitytest.NoticesBackend{New: func(t *testing.T) identity.NoticeStore { return sqlstore.NewNotices(open(t)) }})
	})
}
