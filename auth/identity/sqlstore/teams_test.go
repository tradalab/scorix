package sqlstore_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/tradalab/scorix/auth/identity/identitytest"
	"github.com/tradalab/scorix/auth/identity/sqlstore"
	"github.com/tradalab/scorix/auth/internal/dbtest"
)

func TestSQLiteTeams(t *testing.T) {
	identitytest.RunTeams(t, identitytest.TeamsBackend{New: func(t *testing.T) identitytest.Teams {
		db := connect(t, "sqlite", filepath.Join(t.TempDir(), "app.dat"))
		if err := sqlstore.Migrate(context.Background(), db, "sqlite"); err != nil {
			t.Fatal(err)
		}
		return sqlstore.NewTeams(db)
	}})
}

func TestPostgresTeams(t *testing.T) {
	dsn := os.Getenv("SCORIX_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set SCORIX_TEST_POSTGRES_DSN to run against Postgres")
	}
	identitytest.RunTeams(t, identitytest.TeamsBackend{New: func(t *testing.T) identitytest.Teams {
		db := connect(t, "pgx", dbtest.Postgres(t, dsn))
		if err := sqlstore.Migrate(context.Background(), db, "postgres"); err != nil {
			t.Fatal(err)
		}
		return sqlstore.NewTeams(db)
	}})
}
