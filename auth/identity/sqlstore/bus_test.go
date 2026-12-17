package sqlstore_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/memory"
	"github.com/tradalab/scorix/auth/identity/sqlstore"
	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/kernel"
)

type countingEngine struct{ calls atomic.Int64 }

func (e *countingEngine) Check(context.Context, authz.Request) (authz.Decision, error) {
	e.calls.Add(1)
	return authz.Decision{Allow: true}, nil
}

func pgBus(t *testing.T, dsn string) *sqlstore.PGBus {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	b, err := sqlstore.NewPGBus(ctx, connect(t, "pgx", dsn))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Close)
	return b
}

func within(t *testing.T, d time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("not within %s", d)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestAForgetOnOneReplicaClearsTheOtherReplicasDecisionsWithinASecond(t *testing.T) {
	dsn := postgresDSN(t)
	one, two := pgBus(t, dsn), pgBus(t, dsn)
	e1, e2 := &countingEngine{}, &countingEngine{}
	a1 := authz.New(e1, authz.Options{Bus: one})
	a2 := authz.New(e2, authz.Options{Bus: two})
	t.Cleanup(a1.Close)
	t.Cleanup(a2.Close)
	ctx := context.Background()
	r := authz.Request{Subject: authz.Entity{Type: "user", ID: "ana"}, Action: "doc.read"}
	for range 2 {
		if _, err := a2.Check(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	if n := e2.calls.Load(); n != 1 {
		t.Fatalf("the second check was not cached: %d engine calls", n)
	}
	before := a2.Generation()
	a1.Forget()
	within(t, time.Second, func() bool { return a2.Generation() > before })
	if _, err := a2.Check(ctx, r); err != nil {
		t.Fatal(err)
	}
	if n := e2.calls.Load(); n != 2 {
		t.Fatalf("the other replica answered from its cache after the Forget: %d engine calls", n)
	}
}

func TestAStampForgottenOnOneReplicaIsReadAgainOnTheOther(t *testing.T) {
	dsn := postgresDSN(t)
	one, two := pgBus(t, dsn), pgBus(t, dsn)
	users := memory.NewUsers()
	ctx := context.Background()
	u := identity.User{ID: "u-ana", Login: "ana", Stamp: "s1"}
	if err := users.Create(ctx, u); err != nil {
		t.Fatal(err)
	}
	s1 := &identity.UserStamps{Users: users, Bus: one, TTL: time.Hour}
	s2 := &identity.UserStamps{Users: users, Bus: two, TTL: time.Hour}
	defer s1.Listen()()
	defer s2.Listen()()
	p := kernel.Principal{Kind: kernel.User, ID: u.ID}
	first, err := s2.Stamp(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	u.Disabled = true
	if err := users.Update(ctx, u); err != nil {
		t.Fatal(err)
	}
	if got, err := s2.Stamp(ctx, p); err != nil || got != first {
		t.Fatalf("the cached stamp was not reused: %q, %v", got, err)
	}
	s1.Forget(u.ID)
	within(t, time.Second, func() bool {
		_, err := s2.Stamp(ctx, p)
		return err != nil
	})
}

func TestABusThatLostItsConnectionTellsSubscribersToDropEverything(t *testing.T) {
	dsn := postgresDSN(t)
	b := pgBus(t, dsn)
	var all atomic.Int64
	defer b.Subscribe(func(kind, _ string) {
		if kind == identity.InvalidateAll {
			all.Add(1)
		}
	})()
	admin := connect(t, "pgx", dsn)
	if _, err := admin.Exec(`SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE query LIKE 'LISTEN ` + sqlstore.BusChannel + `%' AND datname = current_database() AND pid <> pg_backend_pid()`); err != nil {
		t.Fatal(err)
	}
	within(t, 5*time.Second, func() bool { return all.Load() > 0 })
}

func TestTheBusRefusesADatabaseThatIsNotPostgres(t *testing.T) {
	db := connect(t, "sqlite", t.TempDir()+"/app.dat")
	if _, err := sqlstore.NewPGBus(context.Background(), db); err == nil {
		t.Fatal("a SQLite database got a Postgres bus")
	}
}
