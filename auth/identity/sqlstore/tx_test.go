package sqlstore_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/events"
	"github.com/tradalab/scorix/auth/identity/memory"
	"github.com/tradalab/scorix/auth/identity/sqlstore"
	"github.com/tradalab/scorix/kernel"
)

type failingOutbox struct{ identity.Outbox }

func (failingOutbox) Add(context.Context, string, identity.Event) error {
	return errors.New("the outbox is full")
}

func TestAStateChangeAndItsEventCommitTogether(t *testing.T) {
	for name, o := range outboxDBs(t) {
		t.Run(name, func(t *testing.T) {
			db := o.fresh(t)
			db.SetMaxOpenConns(1)
			users, sessions, outbox := sqlstore.NewUsers(db), sqlstore.New(db, nil), sqlstore.NewOutbox(db)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			d := &events.Dispatcher{Sinks: map[string]func(context.Context, identity.Event) error{"hook": func(context.Context, identity.Event) error { return nil }}}
			d.Use(outbox)
			hooks := &identity.Hooks{Record: d.Events}
			change := func(id string, store identity.Outbox, fail error) error {
				d.Use(store)
				ctx, end := identity.Atomic(ctx)
				err := users.Create(ctx, identity.User{ID: id, Login: id, Kind: identity.Person, Stamp: "s1", Created: time.Now(), Updated: time.Now()})
				if err == nil {
					_, err = sessions.DeleteBySubject(ctx, kernel.Principal{Kind: kernel.User, ID: id})
				}
				if err == nil {
					hooks.Emit(ctx, identity.Event{Type: identity.EventUserCreated, User: id})
					err = fail
				}
				end(&err)
				return err
			}
			queued := func() int {
				var n int
				if err := db.Get(&n, `SELECT COUNT(*) FROM scorix_outbox`); err != nil {
					t.Fatal(err)
				}
				return n
			}
			exists := func(id string) bool {
				_, err := users.Get(ctx, id)
				if err != nil && !errors.Is(err, identity.ErrNoUser) {
					t.Fatal(err)
				}
				return err == nil
			}

			boom := errors.New("boom")
			if err := change("rolled-back", outbox, boom); !errors.Is(err, boom) {
				t.Fatalf("a failed unit reported %v", err)
			}
			if exists("rolled-back") || queued() != 0 {
				t.Fatalf("after a rollback: user stored %v, events queued %d; want neither", exists("rolled-back"), queued())
			}

			if err := change("refused-event", failingOutbox{outbox}, nil); err == nil {
				t.Fatal("a unit whose event could not be written committed")
			}
			if exists("refused-event") || queued() != 0 {
				t.Fatalf("after a refused event: user stored %v, events queued %d; want neither", exists("refused-event"), queued())
			}

			if err := change("committed", outbox, nil); err != nil {
				t.Fatal(err)
			}
			if !exists("committed") || queued() != 1 {
				t.Fatalf("after a commit: user stored %v, events queued %d; want the user and one event", exists("committed"), queued())
			}
		})
	}
}

func TestAnInvalidationPublishedInsideAUnitGoesOutOnlyIfItCommits(t *testing.T) {
	for name, o := range outboxDBs(t) {
		t.Run(name, func(t *testing.T) {
			users := sqlstore.NewUsers(o.fresh(t))
			bus := memory.NewBus()
			var got []string
			stop := bus.Subscribe(func(_, id string) { got = append(got, id) })
			defer stop()
			for _, tc := range []struct {
				id   string
				fail error
			}{{"tx-kept", nil}, {"tx-dropped", errors.New("boom")}} {
				ctx, end := identity.Atomic(context.Background())
				if err := users.Create(ctx, identity.User{ID: tc.id, Login: tc.id, Kind: identity.Person, Stamp: "s1", Created: time.Now(), Updated: time.Now()}); err != nil {
					t.Fatal(err)
				}
				if err := bus.Publish(ctx, identity.InvalidateStamp, tc.id); err != nil {
					t.Fatal(err)
				}
				if len(got) > 0 && got[len(got)-1] == tc.id {
					t.Fatalf("%s went out before its unit ended", tc.id)
				}
				err := tc.fail
				end(&err)
			}
			if len(got) != 1 || got[0] != "tx-kept" {
				t.Fatalf("got %v; want only the committed unit's message", got)
			}
		})
	}
}
