package sqlstore_test

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/tradalab/scorix/auth/identity/sqlstore"
	"github.com/tradalab/scorix/auth/internal/dbtest"
)

func TestASerialRunsOneChangeAtATimeAcrossReplicas(t *testing.T) {
	run := func(t *testing.T, dbs []*sqlx.DB) {
		var inside, overlaps atomic.Int32
		var wg sync.WaitGroup
		for i := range 8 {
			s := sqlstore.NewSerial(dbs[i%len(dbs)])
			wg.Go(func() {
				err := s.Serialize(context.Background(), "admins", func(context.Context) error {
					if inside.Add(1) > 1 {
						overlaps.Add(1)
					}
					time.Sleep(5 * time.Millisecond)
					inside.Add(-1)
					return nil
				})
				if err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		if n := overlaps.Load(); n > 0 {
			t.Fatalf("%d changes ran beside another", n)
		}
	}
	t.Run("SQLite", func(t *testing.T) {
		run(t, []*sqlx.DB{connect(t, "sqlite", filepath.Join(t.TempDir(), "app.dat")+"?_pragma=busy_timeout(5000)")})
	})
	t.Run("Postgres", func(t *testing.T) {
		dsn := os.Getenv("SCORIX_TEST_POSTGRES_DSN")
		if dsn == "" {
			t.Skip("set SCORIX_TEST_POSTGRES_DSN to run against Postgres")
		}
		fresh := dbtest.Postgres(t, dsn)
		run(t, []*sqlx.DB{connect(t, "pgx", fresh), connect(t, "pgx", fresh)})
	})
}
