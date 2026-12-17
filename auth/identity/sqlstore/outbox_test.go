package sqlstore_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/events"
	"github.com/tradalab/scorix/auth/identity/sqlstore"
	"github.com/tradalab/scorix/auth/internal/dbtest"
	"github.com/tradalab/scorix/kernel"
)

type outboxDB struct {
	driver, dialect, dsn string
}

func outboxDBs(t *testing.T) map[string]outboxDB {
	t.Helper()
	out := map[string]outboxDB{"sqlite": {"sqlite", "sqlite", filepath.Join(t.TempDir(), "app.dat") + "?_pragma=busy_timeout(5000)"}}
	if dsn := os.Getenv("SCORIX_TEST_POSTGRES_DSN"); dsn != "" {
		out["postgres"] = outboxDB{"pgx", "postgres", dbtest.Postgres(t, dsn)}
	}
	return out
}

func (o outboxDB) open(t *testing.T) *sqlx.DB {
	t.Helper()
	db := connect(t, o.driver, o.dsn)
	if err := sqlstore.Migrate(context.Background(), db, o.dialect); err != nil {
		t.Fatal(err)
	}
	return db
}

func (o outboxDB) fresh(t *testing.T) *sqlx.DB {
	t.Helper()
	db := o.open(t)
	if _, err := db.Exec(`DELETE FROM scorix_outbox`); err != nil {
		t.Fatal(err)
	}
	return db
}

type recorder struct {
	mu  sync.Mutex
	got []identity.Event
}

func (r *recorder) sink(_ context.Context, e identity.Event) error {
	r.mu.Lock()
	r.got = append(r.got, e)
	r.mu.Unlock()
	return nil
}

func (r *recorder) events() []identity.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]identity.Event(nil), r.got...)
}

func TestAnEventWrittenToTheOutboxSurvivesARestart(t *testing.T) {
	for name, o := range outboxDBs(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			first := o.fresh(t)
			down := &events.Dispatcher{Sinks: map[string]func(context.Context, identity.Event) error{"hook": func(context.Context, identity.Event) error { return nil }}}
			down.Use(sqlstore.NewOutbox(first))
			at := time.Date(2026, 12, 12, 9, 30, 0, 123456000, time.UTC)
			down.Events(ctx, identity.Event{Type: identity.EventSignInSucceeded, Actor: kernel.Principal{Kind: kernel.User, ID: "ana"}, User: "ana", At: at,
				Data: map[string]any{"amr": []string{"pwd", "otp"}, "count": 3}})
			if err := first.Close(); err != nil {
				t.Fatal(err)
			}

			var r recorder
			up := &events.Dispatcher{Sinks: map[string]func(context.Context, identity.Event) error{"hook": r.sink}}
			up.Use(sqlstore.NewOutbox(o.open(t)))
			for range 2 {
				if _, err := up.Drain(ctx); err != nil {
					t.Fatal(err)
				}
			}
			got := r.events()
			if len(got) != 1 {
				t.Fatalf("delivered %d events after the restart; want 1", len(got))
			}
			e := got[0]
			raw, _ := json.Marshal(e.Data)
			if e.Type != identity.EventSignInSucceeded || e.User != "ana" || e.Actor.ID != "ana" || e.Actor.Kind != kernel.User || !e.At.Equal(at) ||
				string(raw) != `{"amr":["pwd","otp"],"count":3}` {
				t.Fatalf("event came back as %+v, data %s", e, raw)
			}
		})
	}
}

func TestADeliveredOutboxEntryIsNotDeliveredAgain(t *testing.T) {
	for name, o := range outboxDBs(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			db := o.fresh(t)
			var r recorder
			d := &events.Dispatcher{Sinks: map[string]func(context.Context, identity.Event) error{"a": r.sink, "b": r.sink}}
			d.Use(sqlstore.NewOutbox(db))
			d.Events(ctx, identity.Event{Type: identity.EventUserCreated, User: "bo"})
			for range 3 {
				if _, err := d.Drain(ctx); err != nil {
					t.Fatal(err)
				}
			}
			var left int
			if err := db.Get(&left, `SELECT COUNT(*) FROM scorix_outbox`); err != nil {
				t.Fatal(err)
			}
			if n := len(r.events()); n != 2 || left != 0 {
				t.Fatalf("delivered %d, rows left %d; want one per sink and none left", n, left)
			}
		})
	}
}

func TestAGivenUpOutboxEntryKeepsItsLastErrorAndIsNotClaimed(t *testing.T) {
	for name, o := range outboxDBs(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			ob := sqlstore.NewOutbox(o.fresh(t))
			if err := ob.Add(ctx, "hook", identity.Event{Type: identity.EventUserCreated}); err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			es, err := ob.Claim(ctx, now, time.Minute, 10)
			if err != nil || len(es) != 1 {
				t.Fatalf("claimed %v, %v", es, err)
			}
			if again, err := ob.Claim(ctx, now, time.Minute, 10); err != nil || len(again) != 0 {
				t.Fatalf("a leased entry was claimed again: %v, %v", again, err)
			}
			if err := ob.Retry(ctx, es[0].ID, time.Time{}, "receiver gone"); err != nil {
				t.Fatal(err)
			}
			if later, err := ob.Claim(ctx, now.Add(time.Hour), time.Minute, 10); err != nil || len(later) != 0 {
				t.Fatalf("a given-up entry was claimed: %v, %v", later, err)
			}
			var last string
			if err := ob.DB.Get(&last, `SELECT last_error FROM scorix_outbox WHERE dead = 1`); err != nil || last != "receiver gone" {
				t.Fatalf("last error %q, %v", last, err)
			}
		})
	}
}

func TestTwoDispatchersOnOnePostgresDeliverEachEventOnce(t *testing.T) {
	o, ok := outboxDBs(t)["postgres"]
	if !ok {
		t.Skip("set SCORIX_TEST_POSTGRES_DSN to run against Postgres")
	}
	ctx := context.Background()
	writer := &events.Dispatcher{Sinks: map[string]func(context.Context, identity.Event) error{"hook": nil}}
	writer.Use(sqlstore.NewOutbox(o.fresh(t)))
	const sent = 200
	for range sent {
		writer.Events(ctx, identity.Event{Type: identity.EventUserUpdated})
	}
	var delivered atomic.Int64
	sink := func(context.Context, identity.Event) error {
		delivered.Add(1)
		time.Sleep(time.Millisecond)
		return nil
	}
	var wg sync.WaitGroup
	for range 2 {
		d := &events.Dispatcher{Batch: 10, Sinks: map[string]func(context.Context, identity.Event) error{"hook": sink}}
		d.Use(sqlstore.NewOutbox(o.open(t)))
		wg.Go(func() {
			if _, err := d.Drain(ctx); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if n := delivered.Load(); n != sent {
		t.Fatalf("delivered %d times; want each of %d events once", n, sent)
	}
}
