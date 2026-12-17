package sqlstore_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/sqlstore"
	"github.com/tradalab/scorix/auth/internal/dbtest"
)

func TestParallelGuessesOnTwoReplicasAreSerializedPerKey(t *testing.T) {
	dsn := postgresDSN(t)
	replicas := []*sqlstore.Users{sqlstore.NewUsers(connect(t, "pgx", dsn)), sqlstore.NewUsers(connect(t, "pgx", dsn))}
	var inside, most, other atomic.Int64
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			release, err := replicas[i%2].HoldThrottle(context.Background(), identity.AccountKey("ana"))
			if err != nil {
				t.Error(err)
				return
			}
			now := inside.Add(1)
			for {
				m := most.Load()
				if now <= m || most.CompareAndSwap(m, now) {
					break
				}
			}
			time.Sleep(20 * time.Millisecond)
			inside.Add(-1)
			release()
		})
	}
	wg.Go(func() {
		release, err := replicas[1].HoldThrottle(context.Background(), identity.AccountKey("bo"))
		if err != nil {
			t.Error(err)
			return
		}
		other.Add(1)
		release()
	})
	wg.Wait()
	if most.Load() != 1 || other.Load() != 1 {
		t.Fatalf("at most %d attempts on one key ran together, another key ran %d", most.Load(), other.Load())
	}
}

func TestAHoldWhoseContextEndsWhileWaitingGivesUp(t *testing.T) {
	dsn := postgresDSN(t)
	one, two := sqlstore.NewUsers(connect(t, "pgx", dsn)), sqlstore.NewUsers(connect(t, "pgx", dsn))
	release, err := one.HoldThrottle(context.Background(), identity.AccountKey("cy"))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := two.HoldThrottle(ctx, identity.AccountKey("cy")); err == nil {
		t.Fatal("a second replica took a held key")
	}
}

func jobReplicas(t *testing.T, db outboxDB) []*sqlstore.Users {
	t.Helper()
	out := []*sqlstore.Users{sqlstore.NewUsers(db.open(t))}
	for range 2 {
		out = append(out, sqlstore.NewUsers(connect(t, db.driver, db.dsn)))
	}
	return out
}

func claimsAt(t *testing.T, replicas []*sqlstore.Users, job string, at time.Time) int {
	t.Helper()
	var won atomic.Int64
	var wg sync.WaitGroup
	for i := range 9 {
		wg.Go(func() {
			ok, err := replicas[i%len(replicas)].ClaimJob(context.Background(), job, at.Add(time.Duration(i)*time.Second), 24*time.Hour)
			if err != nil {
				t.Error(err)
			}
			if ok {
				won.Add(1)
			}
		})
	}
	wg.Wait()
	return int(won.Load())
}

func TestADailyJobRunsOnceAcrossReplicas(t *testing.T) {
	dbs := map[string]outboxDB{"sqlite": {"sqlite", "sqlite", filepath.Join(t.TempDir(), "app.dat") + "?_pragma=busy_timeout(5000)"}}
	if dsn := os.Getenv("SCORIX_TEST_POSTGRES_DSN"); dsn != "" {
		dbs["postgres"] = outboxDB{"pgx", "postgres", dbtest.Postgres(t, dsn)}
	}
	for _, name := range []string{"sqlite", "postgres"} {
		t.Run(name, func(t *testing.T) {
			db, ok := dbs[name]
			if !ok {
				t.Skip("set SCORIX_TEST_POSTGRES_DSN to run against Postgres")
			}
			replicas := jobReplicas(t, db)
			day := time.Date(2026, 12, 13, 3, 0, 0, 0, time.UTC)
			if n := claimsAt(t, replicas, "disable-inactive", day); n != 1 {
				t.Fatalf("on the first day %d replicas ran the job, want 1", n)
			}
			if n := claimsAt(t, replicas, "disable-inactive", day.Add(23*time.Hour)); n != 0 {
				t.Fatalf("within the day %d replicas ran it again", n)
			}
			if n := claimsAt(t, replicas, "audit-sweep", day.Add(23*time.Hour)); n != 1 {
				t.Fatalf("another job ran on %d replicas, want 1", n)
			}
			if n := claimsAt(t, replicas, "disable-inactive", day.Add(25*time.Hour)); n != 1 {
				t.Fatalf("on the next day %d replicas ran the job, want 1", n)
			}
		})
	}
}

func TestOnSQLiteNoHoldWaitsAndThereIsNoBus(t *testing.T) {
	db := connect(t, "sqlite", t.TempDir()+"/app.dat")
	u := sqlstore.NewUsers(db)
	h1, err := u.HoldThrottle(context.Background(), "k")
	if err != nil {
		t.Fatal(err)
	}
	h2, err := u.HoldThrottle(context.Background(), "k")
	if err != nil {
		t.Fatal(err)
	}
	h1()
	h2()
	if b, stop, err := u.OpenBus(context.Background()); err != nil || b != nil {
		t.Fatalf("a bus on SQLite: %v %v", b, err)
	} else {
		stop()
	}
}

func TestAttemptsOnManyLoginsLeaveConnectionsToSettleThem(t *testing.T) {
	db := connect(t, "pgx", postgresDSN(t))
	db.SetMaxOpenConns(4)
	users := sqlstore.NewUsers(db)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for i := range 30 {
		wg.Go(func() {
			release, err := users.HoldThrottle(ctx, identity.AccountKey(fmt.Sprint("made-up-", i)))
			if err != nil {
				t.Error(err)
				return
			}
			defer release()
			if _, err := db.ExecContext(ctx, `SELECT pg_sleep(0.01)`); err != nil {
				t.Errorf("an attempt that holds its key got no second connection: %v", err)
			}
		})
	}
	wg.Wait()
}
