package sqlstore_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/sqlstore"
	"github.com/tradalab/scorix/auth/internal/dbtest"
)

func throttleDBs(t *testing.T) map[string]*sqlx.DB {
	t.Helper()
	ctx := context.Background()
	lite := connect(t, "sqlite", filepath.Join(t.TempDir(), "app.dat"))
	if err := sqlstore.Migrate(ctx, lite, "sqlite"); err != nil {
		t.Fatal(err)
	}
	out := map[string]*sqlx.DB{"sqlite": lite}
	if dsn := os.Getenv("SCORIX_TEST_POSTGRES_DSN"); dsn != "" {
		pg := connect(t, "pgx", dbtest.Postgres(t, dsn))
		if err := sqlstore.Migrate(ctx, pg, "postgres"); err != nil {
			t.Fatal(err)
		}
		out["postgres"] = pg
	}
	return out
}

func TestSweepDropsOnlyThrottleKeysIdleSinceBeforeTheCutoff(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	for name, db := range throttleDBs(t) {
		t.Run(name, func(t *testing.T) {
			var creds identity.CredentialStore = sqlstore.NewUsers(db)
			for key, at := range map[string]time.Time{
				identity.AccountKey("old"): now.Add(-2 * identity.ThrottleRetention),
				identity.IPKey("10.0.0.1"): now.Add(-identity.ThrottleRetention - time.Second),
				identity.AccountKey("new"): now.Add(-time.Minute),
			} {
				if err := creds.Fail(ctx, key, at); err != nil {
					t.Fatal(err)
				}
			}
			sw, ok := creds.(identity.ThrottleSweeper)
			if !ok {
				t.Fatal("the SQL credential store is no ThrottleSweeper")
			}
			if n, err := sw.Sweep(ctx, now.Add(-identity.ThrottleRetention)); err != nil || n != 2 {
				t.Fatalf("Sweep = %d %v, want 2", n, err)
			}
			if th, err := creds.Throttle(ctx, identity.AccountKey("new")); err != nil || th.Fails != 1 {
				t.Fatalf("a recent key = %+v %v, want it kept", th, err)
			}
			if th, err := creds.Throttle(ctx, identity.AccountKey("old")); err != nil || th.Fails != 0 {
				t.Fatalf("an idle key = %+v %v, want it gone", th, err)
			}
		})
	}
}
