package sqlstore_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/jmoiron/sqlx"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/identitytest"
	"github.com/tradalab/scorix/auth/identity/sqlstore"
	"github.com/tradalab/scorix/auth/internal/dbtest"
)

func sqlBackends(t *testing.T) map[string]func(t *testing.T) outboxDB {
	t.Helper()
	out := map[string]func(t *testing.T) outboxDB{
		"SQLite": func(t *testing.T) outboxDB {
			return outboxDB{"sqlite", "sqlite", filepath.Join(t.TempDir(), "app.dat") + "?_pragma=busy_timeout(5000)"}
		},
	}
	if dsn := os.Getenv("SCORIX_TEST_POSTGRES_DSN"); dsn != "" {
		out["Postgres"] = func(t *testing.T) outboxDB { return outboxDB{"pgx", "postgres", dbtest.Postgres(t, dsn)} }
	}
	return out
}

func eachSQL(t *testing.T, fn func(t *testing.T, fresh func(t *testing.T) outboxDB)) {
	for _, name := range []string{"SQLite", "Postgres"} {
		t.Run(name, func(t *testing.T) {
			fresh, ok := sqlBackends(t)[name]
			if !ok {
				t.Skip("set SCORIX_TEST_POSTGRES_DSN to run against Postgres")
			}
			fn(t, fresh)
		})
	}
}

func TestSQLOutbox(t *testing.T) {
	eachSQL(t, func(t *testing.T, fresh func(t *testing.T) outboxDB) {
		identitytest.RunOutbox(t, identitytest.OutboxBackend{Joins: true, New: func(t *testing.T) (identity.Outbox, func() identity.Outbox) {
			db := fresh(t)
			return sqlstore.NewOutbox(db.open(t)), func() identity.Outbox { return sqlstore.NewOutbox(connect(t, db.driver, db.dsn)) }
		}})
	})
}

func TestPGBusConformance(t *testing.T) {
	dsn := postgresDSN(t)
	identitytest.RunBus(t, identitytest.BusBackend{New: func(t *testing.T) (identity.Bus, func() identity.Bus) {
		return pgBus(t, dsn), func() identity.Bus { return pgBus(t, dsn) }
	}})
}

func replicasOn(t *testing.T, db outboxDB, n int) []*sqlx.DB {
	t.Helper()
	out := []*sqlx.DB{db.open(t)}
	for len(out) < n {
		out = append(out, connect(t, db.driver, db.dsn))
	}
	return out
}

func TestSQLJobClaims(t *testing.T) {
	eachSQL(t, func(t *testing.T, fresh func(t *testing.T) outboxDB) {
		identitytest.RunJobs(t, identitytest.JobsBackend{New: func(t *testing.T, n int) []identity.JobClaimer {
			var out []identity.JobClaimer
			for i, db := range replicasOn(t, fresh(t), n) {
				if i%2 == 0 {
					out = append(out, sqlstore.NewUsers(db))
				} else {
					out = append(out, sqlstore.New(db, nil))
				}
			}
			return out
		}})
	})
}

func TestSQLThrottleHolds(t *testing.T) {
	eachSQL(t, func(t *testing.T, fresh func(t *testing.T) outboxDB) {
		db := fresh(t)
		identitytest.RunThrottleHolds(t, identitytest.HoldBackend{Exclusive: db.driver == "pgx", New: func(t *testing.T, n int) []identity.ThrottleHolder {
			var out []identity.ThrottleHolder
			for _, x := range replicasOn(t, db, n) {
				out = append(out, sqlstore.NewUsers(x))
			}
			return out
		}})
	})
}
