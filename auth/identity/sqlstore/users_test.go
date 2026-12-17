package sqlstore_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/identitytest"
	"github.com/tradalab/scorix/auth/identity/sqlstore"
	"github.com/tradalab/scorix/auth/internal/dbtest"
)

func TestSQLiteUsers(t *testing.T) {
	identitytest.RunUsers(t, identitytest.UsersBackend{New: func(t *testing.T) identitytest.Users {
		db := connect(t, "sqlite", filepath.Join(t.TempDir(), "app.dat")+"?_pragma=busy_timeout(5000)")
		if err := sqlstore.Migrate(context.Background(), db, "sqlite"); err != nil {
			t.Fatal(err)
		}
		return sqlstore.NewUsers(db)
	}})
}

func TestPostgresUsers(t *testing.T) {
	dsn := os.Getenv("SCORIX_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set SCORIX_TEST_POSTGRES_DSN to run against Postgres")
	}
	identitytest.RunUsers(t, identitytest.UsersBackend{New: func(t *testing.T) identitytest.Users {
		db := connect(t, "pgx", dbtest.Postgres(t, dsn))
		if err := sqlstore.Migrate(context.Background(), db, "postgres"); err != nil {
			t.Fatal(err)
		}
		return sqlstore.NewUsers(db)
	}})
}

func TestATemporaryPasswordFromBeforeItsTimeWasKeptStillCountsFromUpdated(t *testing.T) {
	for name, o := range outboxDBs(t) {
		t.Run(name, func(t *testing.T) {
			db := o.open(t)
			ctx := context.Background()
			users := sqlstore.NewUsers(db)
			updated := time.UnixMicro(time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC).UnixMicro())
			for _, u := range []identity.User{
				{ID: "temp", Login: "temp", Kind: identity.Person, MustChange: true, Stamp: "s", Created: updated, Updated: updated},
				{ID: "own", Login: "own", Kind: identity.Person, Stamp: "s", Created: updated, Updated: updated},
			} {
				if err := users.Create(ctx, u); err != nil {
					t.Fatal(err)
				}
			}
			if err := sqlstore.MigrateDownTo(ctx, db, o.dialect, 14); err != nil {
				t.Fatal(err)
			}
			if err := sqlstore.Migrate(ctx, db, o.dialect); err != nil {
				t.Fatal(err)
			}
			for id, want := range map[string]time.Time{"temp": updated, "own": {}} {
				u, err := users.Get(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				if !u.MustChangeSince.Equal(want) {
					t.Errorf("%s after the upgrade: must change since %v, want %v", id, u.MustChangeSince, want)
				}
			}
		})
	}
}

func TestTheUpgradeMarksADisabledProviderAccountThatNeverSignedInAsPending(t *testing.T) {
	for name, o := range outboxDBs(t) {
		t.Run(name, func(t *testing.T) {
			db := o.open(t)
			ctx := context.Background()
			users := sqlstore.NewUsers(db)
			at := time.UnixMicro(time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC).UnixMicro())
			oidc := "oidc:https://idp.example"
			for _, u := range []identity.User{
				{ID: "waiting", Login: "waiting", Kind: identity.Person, Source: oidc, Disabled: true},
				{ID: "signed", Login: "signed", Kind: identity.Person, Source: oidc, Disabled: true},
				{ID: "local", Login: "local", Kind: identity.Person, Source: "local", Disabled: true},
				{ID: "enabled", Login: "enabled", Kind: identity.Person, Source: oidc},
			} {
				u.Stamp, u.Created, u.Updated = "s", at, at
				if err := users.Create(ctx, u); err != nil {
					t.Fatal(err)
				}
			}
			if err := users.SetLastSignIn(ctx, "signed", at); err != nil {
				t.Fatal(err)
			}
			if err := sqlstore.MigrateDownTo(ctx, db, o.dialect, 18); err != nil {
				t.Fatal(err)
			}
			if err := sqlstore.Migrate(ctx, db, o.dialect); err != nil {
				t.Fatal(err)
			}
			for id, want := range map[string]bool{"waiting": true, "signed": false, "local": false, "enabled": false} {
				u, err := users.Get(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				if u.Pending != want {
					t.Errorf("%s after the upgrade: pending %v, want %v", id, u.Pending, want)
				}
			}
		})
	}
}

func TestAnOwnerTheDirectoryNeverHeldIsClearedByTheUpgrade(t *testing.T) {
	for name, o := range outboxDBs(t) {
		t.Run(name, func(t *testing.T) {
			db := o.open(t)
			ctx := context.Background()
			users := sqlstore.NewUsers(db)
			deleted := identity.NewID()
			for login, owner := range map[string]string{"ana": "", "by-ana": "ana", "by-proxy": "someone@proxy.example", "by-deleted": deleted} {
				kind := identity.Service
				if owner == "" {
					kind = identity.Person
				}
				if err := users.Create(ctx, identity.User{ID: login, Login: login, Kind: kind, Owner: owner, Stamp: "s", Disabled: login == "by-proxy", Created: time.Now(), Updated: time.Now()}); err != nil {
					t.Fatal(err)
				}
			}
			if err := sqlstore.MigrateDownTo(ctx, db, o.dialect, 19); err != nil {
				t.Fatal(err)
			}
			if err := sqlstore.Migrate(ctx, db, o.dialect); err != nil {
				t.Fatal(err)
			}
			for id, want := range map[string]string{"by-ana": "ana", "by-proxy": "", "by-deleted": deleted} {
				u, err := users.Get(ctx, id)
				if err != nil || u.Owner != want || u.Disabled != (id == "by-proxy") {
					t.Errorf("%s after the upgrade: owner %q, disabled %v, %v; want owner %q", id, u.Owner, u.Disabled, err, want)
				}
			}
		})
	}
}
