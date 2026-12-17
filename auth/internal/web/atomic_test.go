package web

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/events"
	"github.com/tradalab/scorix/auth/identity/memory"
	"github.com/tradalab/scorix/auth/identity/sqlstore"
	"github.com/tradalab/scorix/kernel"
)

type brokenSessions struct {
	identity.SessionStore
	fail atomic.Bool
}

func (b *brokenSessions) BySubject(ctx context.Context, p kernel.Principal) ([]identity.Session, error) {
	if b.fail.Load() {
		return nil, errors.New("the session store went away")
	}
	return b.SessionStore.BySubject(ctx, p)
}

func sqlAccounts(t *testing.T, db *sqlx.DB, sessions identity.SessionStore) (*Accounts, *atomic.Int32) {
	t.Helper()
	d := &events.Dispatcher{Sinks: map[string]func(context.Context, identity.Event) error{"hook": func(context.Context, identity.Event) error { return nil }}}
	d.Use(sqlstore.NewOutbox(db))
	teams := sqlstore.NewTeams(db)
	forgot := &atomic.Int32{}
	return &Accounts{
		Directory: sqlstore.NewUsers(db),
		Sessions:  &identity.Sessions{Store: sessions},
		Stores:    identity.Stores{Teams: teams, Bindings: teams, Serial: sqlstore.NewSerial(db)},
		Hooks:     &identity.Hooks{Record: d.Events},
		Forget:    func(string) { forgot.Add(1) },
		AdminRole: testAdminRole,
	}, forgot
}

func TestADisabledUserAndItsEventCommitTogether(t *testing.T) {
	for _, r := range replicaDBs(t) {
		t.Run(r.name, func(t *testing.T) {
			db, _ := replicaPair(t, r)
			db.SetMaxOpenConns(1)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			sessions := &brokenSessions{SessionStore: sqlstore.New(db, nil)}
			acc, forgot := sqlAccounts(t, db, sessions)
			u, err := acc.Create(ctx, identity.User{Login: "ana"}, "", nil)
			if err != nil {
				t.Fatal(err)
			}
			events := func() int {
				var n int
				if err := db.Get(&n, db.Rebind(`SELECT COUNT(*) FROM scorix_outbox WHERE event LIKE ?`), "%"+identity.EventUserDisabled+"%"); err != nil {
					t.Fatal(err)
				}
				return n
			}
			disabled := func() bool {
				got, err := acc.Directory.Get(ctx, u.ID)
				if err != nil {
					t.Fatal(err)
				}
				return got.Disabled
			}
			before := forgot.Load()
			sessions.fail.Store(true)
			if _, err := acc.Update(ctx, u.ID, UserChange{Disabled: new(true)}); err == nil {
				t.Fatal("a disable whose sessions could not end reported success")
			}
			if disabled() || events() != 0 || forgot.Load() != before {
				t.Fatalf("after a failure past the write: disabled %v, events %d, stamps forgotten %d; want none", disabled(), events(), forgot.Load()-before)
			}
			sessions.fail.Store(false)
			if _, err := acc.Update(ctx, u.ID, UserChange{Disabled: new(true)}); err != nil {
				t.Fatal(err)
			}
			if !disabled() || events() != 1 || forgot.Load() == before {
				t.Fatalf("after a commit: disabled %v, events %d; want the user disabled with one event", disabled(), events())
			}
		})
	}
}

type slowUsers struct{ *memory.Users }

func (s slowUsers) Get(ctx context.Context, id string) (identity.User, error) {
	time.Sleep(time.Millisecond)
	return s.Users.Get(ctx, id)
}

func memoryAccounts() *Accounts {
	teams := memory.NewTeams()
	return &Accounts{Directory: slowUsers{memory.NewUsers()}, Sessions: &identity.Sessions{Store: memory.NewSessions()},
		Stores: identity.Stores{Teams: teams, Bindings: teams}, AdminRole: testAdminRole}
}

func TestTheLastAdminGuardStillHoldsInsideATransaction(t *testing.T) {
	pairs := map[string]func(t *testing.T) []*Accounts{"memory": func(*testing.T) []*Accounts {
		acc := memoryAccounts()
		return []*Accounts{acc, acc}
	}}
	for _, r := range replicaDBs(t) {
		if r.dialect == "sqlite" {
			continue
		}
		pairs[r.name] = func(t *testing.T) []*Accounts {
			one, two := replicaPair(t, r)
			accs := []*Accounts{}
			for _, db := range []*sqlx.DB{one, two} {
				acc, _ := sqlAccounts(t, db, sqlstore.New(db, nil))
				accs = append(accs, acc)
			}
			return accs
		}
	}
	for name, pair := range pairs {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			accs := pair(t)
			var ids []string
			for _, login := range []string{"root", "ana", "bo"} {
				u, err := accs[0].Create(ctx, identity.User{Login: login}, "", []string{testAdminRole})
				if err != nil {
					t.Fatal(err)
				}
				ids = append(ids, u.ID)
			}
			for round := range 5 {
				var wg sync.WaitGroup
				for i, id := range ids {
					acc := accs[i%2]
					wg.Go(func() {
						var err error
						switch (i + round) % 3 {
						case 0:
							err = acc.Delete(ctx, id)
						case 1:
							u, gerr := acc.Directory.Get(ctx, id)
							if gerr != nil {
								t.Error(gerr)
								return
							}
							_, err = acc.SetRoles(ctx, u, nil)
						default:
							err = func() (err error) {
								ctx, end := identity.Atomic(ctx)
								defer end(&err)
								_, err = acc.Update(ctx, id, UserChange{Disabled: new(true)})
								return err
							}()
						}
						if err != nil && !errors.Is(err, ErrLastAdmin) {
							t.Error(err)
						}
					})
				}
				wg.Wait()
				var left []string
				for _, id := range ids {
					u, err := accs[0].Directory.Get(ctx, id)
					if errors.Is(err, identity.ErrNoUser) {
						continue
					}
					if err != nil {
						t.Fatal(err)
					}
					if held, err := accs[0].Holds(ctx, u, testAdminRole); err != nil {
						t.Fatal(err)
					} else if held {
						left = append(left, id)
					}
				}
				if len(left) != 1 {
					t.Fatalf("round %d left %d enabled admins; want exactly one", round, len(left))
				}
				ids = left
				for _, login := range []string{"a", "b"} {
					u, err := accs[0].Create(ctx, identity.User{Login: fmt.Sprintf("%s%d", login, round)}, "", []string{testAdminRole})
					if err != nil {
						t.Fatal(err)
					}
					ids = append(ids, u.ID)
				}
			}
		})
	}
}
