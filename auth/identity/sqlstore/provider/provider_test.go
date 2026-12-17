package provider

import (
	"context"
	"database/sql"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/backend"
	"github.com/tradalab/scorix/auth/internal/dbtest"
	"github.com/tradalab/scorix/kernel"
)

func fileDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "app.db"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func serve(t *testing.T, open backend.Opener) backend.Backend {
	t.Helper()
	b, err := open(context.Background(), backend.OpenOptions{Serve: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Release)
	return b
}

func TestAnIDTokenIsNeverStoredInTheClear(t *testing.T) {
	t.Setenv("SCORIX_MASTER_KEY", "")
	ctx := context.Background()
	db := fileDB(t)
	open := New(func() *sql.DB { return db }, "sqlite")
	store := serve(t, open).Sessions
	const idToken = "eyJhbGciOiJFUzI1NiJ9.eyJzdWIiOiJhbmEifQ.c2ln"
	now := time.Now()
	sess := identity.Session{ID: identity.IDOf("secret"), Principal: kernel.Principal{Kind: kernel.User, ID: "ana"}, Subject: "ana", IDToken: idToken, Created: now, Seen: now, Expires: now.Add(time.Hour)}
	if err := store.Put(ctx, sess); err != nil {
		t.Fatal(err)
	}
	var stored string
	if err := db.QueryRowContext(ctx, `SELECT id_token FROM scorix_session`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != "" {
		t.Fatalf("with nothing to seal it the id_token was stored as %q", stored)
	}
	got, err := store.Get(ctx, sess.ID)
	if err != nil || got.Subject != "ana" {
		t.Fatalf("the session itself was lost: %+v %v", got, err)
	}

	t.Setenv("SCORIX_MASTER_KEY", "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=")
	sealed := serve(t, open).Sessions
	if err := sealed.Put(ctx, sess); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `SELECT id_token FROM scorix_session`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored == "" || strings.Contains(stored, idToken) {
		t.Fatalf("a sealed id_token is stored as %q", stored)
	}
	if got, err := sealed.Get(ctx, sess.ID); err != nil || got.IDToken != idToken {
		t.Fatalf("the sealed id_token did not open: %v", err)
	}
}

func TestTheCommandLineCannotOpenTheUsersWhileTheAppHoldsThem(t *testing.T) {
	ctx := context.Background()
	db := fileDB(t)
	open := New(func() *sql.DB { return db }, "sqlite")
	b, err := open(ctx, backend.OpenOptions{Serve: true})
	if err != nil {
		t.Fatal(err)
	}
	if n, err := b.Accounts.Count(ctx); err != nil || n != 0 {
		t.Fatalf("%d %v", n, err)
	}
	if _, err := open(ctx, backend.OpenOptions{}); err == nil || !strings.Contains(err.Error(), "the app is running") {
		t.Fatalf("the command line opened a held directory: %v", err)
	}
	if again, err := open(ctx, backend.OpenOptions{Serve: true}); err != nil {
		t.Fatalf("a second server on the same database: %v", err)
	} else {
		again.Release()
	}
	b.Release()
	cli, err := open(ctx, backend.OpenOptions{})
	if err != nil {
		t.Fatalf("after the app let go: %v", err)
	}
	cli.Release()
}

func TestAnUnknownDialectOrAnUnopenedDatabaseRefusesToOpen(t *testing.T) {
	db := fileDB(t)
	if _, err := New(func() *sql.DB { return db }, "mysql")(context.Background(), backend.OpenOptions{}); err == nil || !strings.Contains(err.Error(), "mysql") {
		t.Fatalf("mysql opened: %v", err)
	}
	if _, err := New(func() *sql.DB { return nil }, "sqlite")(context.Background(), backend.OpenOptions{}); err == nil {
		t.Fatal("a database not open yet opened")
	}
}

func TestClaimRolesCountBesideStoredBindings(t *testing.T) {
	ctx := context.Background()
	db := fileDB(t)
	b := serve(t, New(func() *sql.DB { return db }, "sqlite"))
	if err := b.Stores.Bindings.Bind(ctx, identity.RoleBinding{SubjectKind: identity.SubjectUser, SubjectID: "ana", Role: "viewer"}); err != nil {
		t.Fatal(err)
	}
	_, subject, err := b.Authz(nil, func(_ context.Context, user string) []string {
		if user == "ana" {
			return []string{"editor"}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	props, err := subject(ctx, kernel.Principal{Kind: kernel.User, ID: "ana"})
	if err != nil {
		t.Fatal(err)
	}
	roles, _ := props["roles"].([]string)
	if len(roles) != 2 || roles[0] != "viewer" || roles[1] != "editor" {
		t.Fatalf("roles %v, want the binding then the claim role", roles)
	}
}

func TestSQLiteServesOnlyFromAOneConnectionPool(t *testing.T) {
	db := fileDB(t)
	db.SetMaxOpenConns(4)
	open := New(func() *sql.DB { return db }, "sqlite")
	if _, err := open(context.Background(), backend.OpenOptions{Serve: true}); err == nil || !strings.Contains(err.Error(), "allows 4") {
		t.Fatalf("SQLite served from a pool of 4: %v", err)
	}
	db.SetMaxOpenConns(1)
	if b := serve(t, open); b.Shared {
		t.Fatal("a SQLite store says other processes share it")
	}
}

func TestPostgresRefusesAPoolTooSmallToServeFrom(t *testing.T) {
	db, err := sql.Open("pgx", "postgres://127.0.0.1:1/none?connect_timeout=1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for _, n := range []int{1, 2} {
		db.SetMaxOpenConns(n)
		_, err := New(func() *sql.DB { return db }, "postgres")(t.Context(), backend.OpenOptions{Serve: true})
		if err == nil || !strings.Contains(err.Error(), "max_open_conns") {
			t.Fatalf("a Postgres pool of %d: %v", n, err)
		}
	}
}

func TestOnPostgresTheOpenedStoreSharesABusAndHoldsThrottles(t *testing.T) {
	dsn := os.Getenv("SCORIX_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set SCORIX_TEST_POSTGRES_DSN to run against Postgres")
	}
	t.Setenv("SCORIX_MASTER_KEY", base64.StdEncoding.EncodeToString(make([]byte, 32)))
	db, err := sql.Open("pgx", dbtest.Postgres(t, dsn))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	b := serve(t, New(func() *sql.DB { return db }, "postgres"))
	ctx := t.Context()
	bus, stop, err := b.Bus.OpenBus(ctx)
	if err != nil || bus == nil {
		t.Fatalf("the store opened no bus between replicas: %v %v", bus, err)
	}
	defer stop()
	holder := b.Accounts.(identity.ThrottleHolder)
	release, err := holder.HoldThrottle(ctx, "ip:1")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	second, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	if again, err := holder.HoldThrottle(second, "ip:1"); err == nil {
		again()
		t.Fatal("two attempts on one throttle key ran side by side")
	}
}
