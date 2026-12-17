package web

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/jmoiron/sqlx"
	_ "modernc.org/sqlite"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/sqlstore"
	"github.com/tradalab/scorix/auth/internal/dbtest"
)

type replicaDB struct {
	name    string
	dialect string
	open    func(t *testing.T) *sqlx.DB
}

func sqlOpen(t *testing.T, driver, dsn string) *sqlx.DB {
	t.Helper()
	if driver == "sqlite" {
		dsn = dbtest.SQLite(dsn)
	}
	db, err := sqlx.Connect(driver, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func replicaDBs(t *testing.T) []replicaDB {
	out := []replicaDB{{"sqlite", "sqlite", func(t *testing.T) *sqlx.DB {
		path := filepath.Join(t.TempDir(), "app.dat") + "?_pragma=busy_timeout(5000)"
		return sqlOpen(t, "sqlite", path)
	}}}
	dsn := os.Getenv("SCORIX_TEST_POSTGRES_DSN")
	if dsn == "" {
		return out
	}
	return append(out, replicaDB{"postgres", "postgres", func(t *testing.T) *sqlx.DB {
		return sqlOpen(t, "pgx", dbtest.Postgres(t, dsn))
	}})
}

func replicaPair(t *testing.T, r replicaDB) (one, two *sqlx.DB) {
	t.Helper()
	one = r.open(t)
	if err := sqlstore.Migrate(context.Background(), one, r.dialect); err != nil {
		t.Fatal(err)
	}
	two = sqlOpen(t, one.DriverName(), dsnOf(t, one))
	return one, two
}

func dsnOf(t *testing.T, db *sqlx.DB) string {
	t.Helper()
	if db.DriverName() == "pgx" {
		var name string
		if err := db.Get(&name, `SELECT current_database()`); err != nil {
			t.Fatal(err)
		}
		u, err := url.Parse(os.Getenv("SCORIX_TEST_POSTGRES_DSN"))
		if err != nil {
			t.Fatal(err)
		}
		u.Path = "/" + name
		return u.String()
	}
	var seq int
	var name, file string
	if err := db.QueryRow(`PRAGMA database_list`).Scan(&seq, &name, &file); err != nil {
		t.Fatal(err)
	}
	return file + "?_pragma=busy_timeout(5000)"
}

var lifecycleNow = time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)

func dormantUser(t *testing.T, db *sqlx.DB) identity.User {
	t.Helper()
	created := lifecycleNow.Add(-200 * 24 * time.Hour)
	u := identity.User{ID: "u-ana", Login: "ana", Name: "Ana", Kind: identity.Person, Stamp: identity.NewStamp(), Created: created, Updated: created}
	if err := sqlstore.NewUsers(db).Create(context.Background(), u); err != nil {
		t.Fatal(err)
	}
	return u
}

func replicaAccounts(db *sqlx.DB, dir identity.AccountStore, log *eventLog) *Accounts {
	if dir == nil {
		dir = sqlstore.NewUsers(db)
	}
	return &Accounts{Directory: dir, Hooks: log.hooks(), Now: func() time.Time { return lifecycleNow }, AdminRole: testAdminRole}
}

func TestTwoReplicasDisableADormantUserOnce(t *testing.T) {
	for _, r := range replicaDBs(t) {
		t.Run(r.name, func(t *testing.T) {
			one, two := replicaPair(t, r)
			ana := dormantUser(t, one)
			logs := []*eventLog{{}, {}}
			replicas := []*Accounts{replicaAccounts(one, nil, logs[0]), replicaAccounts(two, nil, logs[1])}
			var (
				wg    sync.WaitGroup
				start = make(chan struct{})
				n     [2]int
				errs  [2]error
			)
			for i, acc := range replicas {
				wg.Go(func() {
					<-start
					n[i], errs[i] = acc.DisableInactive(context.Background(), 90*24*time.Hour)
				})
			}
			close(start)
			wg.Wait()
			if errs[0] != nil || errs[1] != nil {
				t.Fatal(errs)
			}
			events := len(logs[0].of(identity.EventUserDisabled)) + len(logs[1].of(identity.EventUserDisabled))
			if n[0]+n[1] != 1 || events != 1 {
				t.Fatalf("disabled %v times with %d user.disabled events, want once", n, events)
			}
			got, err := sqlstore.NewUsers(two).Get(context.Background(), ana.ID)
			if err != nil || !got.Disabled || got.Stamp == ana.Stamp {
				t.Fatalf("the dormant user: %+v, %v", got, err)
			}
		})
	}
}

type editsDuringList struct {
	identity.AccountStore
	edit func()
}

func (e editsDuringList) List(ctx context.Context, q identity.UserQuery) ([]identity.User, string, error) {
	list, next, err := e.AccountStore.List(ctx, q)
	if e.edit != nil {
		e.edit()
	}
	return list, next, err
}

func TestTheDormantDisableKeepsAConcurrentProfileEdit(t *testing.T) {
	for _, r := range replicaDBs(t) {
		t.Run(r.name, func(t *testing.T) {
			one, two := replicaPair(t, r)
			ana := dormantUser(t, one)
			other := replicaAccounts(two, nil, &eventLog{})
			name := "Ana Edited"
			dir := editsDuringList{AccountStore: sqlstore.NewUsers(one), edit: func() {
				if _, err := other.UpdateProfile(context.Background(), ana.ID, Profile{Name: &name}); err != nil {
					t.Error(err)
				}
			}}
			n, err := replicaAccounts(one, dir, &eventLog{}).DisableInactive(context.Background(), 90*24*time.Hour)
			if err != nil || n != 1 {
				t.Fatalf("DisableInactive = %d, %v", n, err)
			}
			got, err := sqlstore.NewUsers(one).Get(context.Background(), ana.ID)
			if err != nil || !got.Disabled || got.Name != name {
				t.Fatalf("after a profile edit raced the disable: disabled %v, name %q, %v", got.Disabled, got.Name, err)
			}
		})
	}
}

func TestTheDisableSkipsAUserSignedInSinceItWasListed(t *testing.T) {
	for _, r := range replicaDBs(t) {
		t.Run(r.name, func(t *testing.T) {
			one, two := replicaPair(t, r)
			ana := dormantUser(t, one)
			dir := editsDuringList{AccountStore: sqlstore.NewUsers(one), edit: func() {
				if err := sqlstore.NewUsers(two).SetLastSignIn(context.Background(), ana.ID, lifecycleNow); err != nil {
					t.Error(err)
				}
			}}
			log := &eventLog{}
			n, err := replicaAccounts(one, dir, log).DisableInactive(context.Background(), 90*24*time.Hour)
			if err != nil || n != 0 || len(log.of(identity.EventUserDisabled)) != 0 {
				t.Fatalf("DisableInactive = %d, %v; want the fresh sign-in to keep the user", n, err)
			}
		})
	}
}
