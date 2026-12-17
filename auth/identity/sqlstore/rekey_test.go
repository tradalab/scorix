package sqlstore_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/sqlstore"
	"github.com/tradalab/scorix/secrets"
)

func eachMigrated(t *testing.T, run func(t *testing.T, db *sqlx.DB)) {
	eachBackend(t, func(t *testing.T, open func(t *testing.T) *sqlx.DB) { run(t, open(t)) })
}

func keepStep(t *testing.T, db *sqlx.DB, key *secrets.Store, name string, expires time.Time) {
	t.Helper()
	if err := sqlstore.NewPending(db, key).Put(context.Background(), identity.Pending{Kind: "local-" + name, Key: name, Value: []byte("step"), Expires: expires}); err != nil {
		t.Fatal(err)
	}
}

func TestARekeyWithTheWrongOldKeyFailsAndDropsNoPendingStep(t *testing.T) {
	eachMigrated(t, func(t *testing.T, db *sqlx.DB) {
		ctx := context.Background()
		key, wrong, fresh := seal(t), seal(t), seal(t)
		keepStep(t, db, key, "live", time.Now().Add(time.Hour))
		if n, err := sqlstore.Rekey(ctx, db, wrong, fresh); err == nil {
			t.Fatalf("a wrong old key re-sealed %d values and reported success", n)
		}
		if p, err := sqlstore.NewPending(db, key).Get(ctx, "local-live", "live", time.Now()); err != nil || string(p.Value) != "step" {
			t.Fatalf("the failed rekey took the pending step: %v", err)
		}
		keepStep(t, db, wrong, "foreign", time.Now().Add(time.Hour))
		if n, err := sqlstore.Rekey(ctx, db, key, fresh); err != nil || n != 1 {
			t.Fatalf("rekey with the right key = %d, %v, want the live step re-sealed", n, err)
		}
		if _, err := sqlstore.NewPending(db, fresh).Get(ctx, "local-live", "live", time.Now()); err != nil {
			t.Fatalf("the live step after the rekey: %v", err)
		}
	})
}

func TestAnExpiredPendingStepNeverStopsARekey(t *testing.T) {
	eachMigrated(t, func(t *testing.T, db *sqlx.DB) {
		keepStep(t, db, seal(t), "old", time.Now().Add(-time.Hour))
		if n, err := sqlstore.Rekey(context.Background(), db, seal(t), seal(t)); err != nil || n != 0 {
			t.Fatalf("rekey with only an expired step of another key = %d, %v", n, err)
		}
	})
}

func TestARekeyThatPanicsGivesItsConnectionBack(t *testing.T) {
	eachMigrated(t, func(t *testing.T, db *sqlx.DB) {
		db.SetMaxOpenConns(1)
		keepStep(t, db, seal(t), "live", time.Now().Add(time.Hour))
		func() {
			defer func() {
				if recover() == nil {
					t.Error("a store with no key did not panic; the test proves nothing")
				}
			}()
			_, _ = sqlstore.Rekey(context.Background(), db, &secrets.Store{}, seal(t))
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := db.PingContext(ctx); err != nil {
			t.Fatalf("the panic kept the only connection: %v", err)
		}
	})
}

func TestARekeyIsRefusedWhileAReplicaRuns(t *testing.T) {
	dsn := postgresDSN(t)
	ctx := context.Background()
	db := connect(t, "pgx", dsn)
	bus := pgBus(t, dsn)
	if _, err := sqlstore.Rekey(ctx, db, seal(t), seal(t)); !errors.Is(err, sqlstore.ErrReplicaRunning) {
		t.Fatalf("a rekey beside a running replica: %v", err)
	}
	bus.Close()
	within(t, 3*time.Second, func() bool {
		_, err := sqlstore.Rekey(ctx, db, seal(t), seal(t))
		return err == nil
	})
}

func TestASerialThatPanicsOutsideItsUnitsTransactionReleasesTheLock(t *testing.T) {
	dsn := postgresDSN(t)
	one, two := connect(t, "pgx", dsn), connect(t, "pgx", dsn)
	ctx, end := identity.Atomic(context.Background())
	var err error
	defer end(&err)
	if _, err := sqlstore.NewUsers(one).Count(ctx); err != nil {
		t.Fatal(err)
	}
	func() {
		defer func() { _ = recover() }()
		_ = sqlstore.NewSerial(two).Serialize(ctx, "admins", func(context.Context) error { panic("boom") })
	}()
	again, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := sqlstore.NewSerial(one).Serialize(again, "admins", func(context.Context) error { return nil }); err != nil {
		t.Fatalf("the panic kept the lock: %v", err)
	}
}
