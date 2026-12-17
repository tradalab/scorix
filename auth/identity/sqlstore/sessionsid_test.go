package sqlstore_test

import (
	"context"
	"os"
	"testing"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/memory"
	"github.com/tradalab/scorix/auth/identity/sqlstore"
	"github.com/tradalab/scorix/kernel"
)

func endsOnlyTheSessionOfItsSID(t *testing.T, store identity.SessionStore) {
	t.Helper()
	ctx := context.Background()
	ss := &identity.Sessions{Store: store}
	ana := kernel.Principal{Kind: kernel.User, ID: "ana"}
	one, err := ss.Start(ctx, identity.Session{Principal: ana, Subject: "https://op ana", SID: "https://op s1"})
	if err != nil {
		t.Fatal(err)
	}
	two, err := ss.Start(ctx, identity.Session{Principal: ana, Subject: "https://op ana", SID: "https://op s2"})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := ss.Get(ctx, one); err != nil || got.SID != "https://op s1" {
		t.Fatalf("the session kept sid %q, %v", got.SID, err)
	}
	if n, err := ss.EndOIDCSession(ctx, ""); err != nil || n != 0 {
		t.Fatalf("an empty sid ended %d, %v", n, err)
	}
	if n, err := ss.EndOIDCSession(ctx, "https://op s1"); err != nil || n != 1 {
		t.Fatalf("ending sid s1 ended %d, %v", n, err)
	}
	if _, err := ss.Get(ctx, one); err == nil {
		t.Fatal("the session of sid s1 lived on")
	}
	if _, err := ss.Get(ctx, two); err != nil {
		t.Fatalf("the session of sid s2 ended: %v", err)
	}
}

func TestABackChannelSIDEndsOnlyItsSessionInEveryStore(t *testing.T) {
	t.Run("memory", func(t *testing.T) { endsOnlyTheSessionOfItsSID(t, memory.NewSessions()) })
	t.Run("sqlite", func(t *testing.T) { endsOnlyTheSessionOfItsSID(t, sqliteBackend(t)()) })
	t.Run("postgres", func(t *testing.T) {
		if os.Getenv("SCORIX_TEST_POSTGRES_DSN") == "" {
			t.Skip("set SCORIX_TEST_POSTGRES_DSN to run against Postgres")
		}
		db := connect(t, "pgx", postgresDSN(t))
		if err := sqlstore.Migrate(context.Background(), db, "postgres"); err != nil {
			t.Fatal(err)
		}
		endsOnlyTheSessionOfItsSID(t, sqlstore.New(db, seal(t)))
	})
}

func endsTheSubjectsSessionsWithoutASID(t *testing.T, store identity.SessionStore) {
	t.Helper()
	ctx := context.Background()
	ss := &identity.Sessions{Store: store}
	ana := kernel.Principal{Kind: kernel.User, ID: "ana"}
	bare, err := ss.Start(ctx, identity.Session{Principal: ana, Subject: "https://op ana"})
	if err != nil {
		t.Fatal(err)
	}
	withSID, err := ss.Start(ctx, identity.Session{Principal: ana, Subject: "https://op ana", SID: "https://op s1"})
	if err != nil {
		t.Fatal(err)
	}
	other, err := ss.Start(ctx, identity.Session{Principal: ana, Subject: "https://op bo"})
	if err != nil {
		t.Fatal(err)
	}
	if n, err := ss.EndOIDCSubjectWithoutSID(ctx, ""); err != nil || n != 0 {
		t.Fatalf("an empty sub ended %d, %v", n, err)
	}
	if n, err := ss.EndOIDCSubjectWithoutSID(ctx, "https://op ana"); err != nil || n != 1 {
		t.Fatalf("ending ana's sessions without a sid ended %d, %v", n, err)
	}
	if _, err := ss.Get(ctx, bare); err == nil {
		t.Fatal("ana's session without a sid lived on")
	}
	for name, secret := range map[string]string{"with a sid": withSID, "of another sub": other} {
		if _, err := ss.Get(ctx, secret); err != nil {
			t.Fatalf("the session %s ended: %v", name, err)
		}
	}
}

func TestABackChannelSubEndsOnlyItsSessionsWithoutASIDInEveryStore(t *testing.T) {
	t.Run("memory", func(t *testing.T) { endsTheSubjectsSessionsWithoutASID(t, memory.NewSessions()) })
	t.Run("sqlite", func(t *testing.T) { endsTheSubjectsSessionsWithoutASID(t, sqliteBackend(t)()) })
	t.Run("postgres", func(t *testing.T) {
		if os.Getenv("SCORIX_TEST_POSTGRES_DSN") == "" {
			t.Skip("set SCORIX_TEST_POSTGRES_DSN to run against Postgres")
		}
		db := connect(t, "pgx", postgresDSN(t))
		if err := sqlstore.Migrate(context.Background(), db, "postgres"); err != nil {
			t.Fatal(err)
		}
		endsTheSubjectsSessionsWithoutASID(t, sqlstore.New(db, seal(t)))
	})
}
