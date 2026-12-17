package events_test

import (
	"github.com/tradalab/scorix/auth/identity"

	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tradalab/scorix/auth/identity/events"
	"github.com/tradalab/scorix/auth/identity/memory"
	"github.com/tradalab/scorix/kernel"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func TestAFailingOutboxSinkIsRetriedWithBackoffThenSucceeds(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: time.Unix(1_700_000_000, 0)}
	calls := 0
	d := &events.Dispatcher{Now: c.now, Backoff: time.Second, Sinks: map[string]func(context.Context, identity.Event) error{
		"hook": func(context.Context, identity.Event) error {
			calls++
			if calls < 3 {
				return errors.New("receiver down")
			}
			return nil
		},
	}}
	o := &memory.Outbox{}
	d.Use(o)
	d.Events(ctx, identity.Event{Type: identity.EventUserCreated, User: "ana"})
	steps := []struct {
		wait      time.Duration
		delivered int
		calls     int
	}{{0, 0, 1}, {999 * time.Millisecond, 0, 1}, {time.Millisecond, 0, 2}, {time.Second, 0, 2}, {time.Second, 1, 3}, {time.Hour, 0, 3}}
	for i, s := range steps {
		c.add(s.wait)
		n, err := d.Drain(ctx)
		if err != nil || n != s.delivered || calls != s.calls {
			t.Fatalf("step %d: delivered %d, calls %d, err %v; want %d, %d", i, n, calls, err, s.delivered, s.calls)
		}
	}
	if o.Pending() != 0 {
		t.Fatalf("%d entries still pending after delivery", o.Pending())
	}
}

func TestAnOutboxEntryIsGivenUpAfterMaxAttempts(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: time.Unix(1_700_000_000, 0)}
	calls := 0
	d := &events.Dispatcher{Now: c.now, Backoff: time.Second, MaxBackoff: time.Second, MaxAttempts: 3, Sinks: map[string]func(context.Context, identity.Event) error{
		"hook": func(context.Context, identity.Event) error { calls++; return errors.New("gone") },
	}}
	o := &memory.Outbox{}
	d.Use(o)
	d.Events(ctx, identity.Event{Type: identity.EventUserCreated})
	for range 10 {
		if _, err := d.Drain(ctx); err != nil {
			t.Fatal(err)
		}
		c.add(time.Second)
	}
	if calls != 3 || o.Pending() != 0 {
		t.Fatalf("calls %d, pending %d; want 3 attempts and the entry given up", calls, o.Pending())
	}
}

func TestEventsBeforeTheOutboxIsAttachedGoThroughAMemoryQueue(t *testing.T) {
	var got []string
	d := &events.Dispatcher{Sinks: map[string]func(context.Context, identity.Event) error{"hook": func(_ context.Context, e identity.Event) error {
		got = append(got, e.Type)
		return nil
	}}}
	d.Events(context.Background(), identity.Event{Type: identity.EventUserDeleted})
	if err := d.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != identity.EventUserDeleted {
		t.Fatalf("delivered %v", got)
	}
}

func TestAWebhookRetriedThroughTheOutboxKeepsItsWebhookID(t *testing.T) {
	var (
		mu  sync.Mutex
		ids []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		ids = append(ids, r.Header.Get("webhook-id"))
		first := len(ids) == 1
		mu.Unlock()
		if first {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer srv.Close()
	sink, err := events.WebhookSink(srv.URL, "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw")
	if err != nil {
		t.Fatal(err)
	}
	c := &clock{t: time.Unix(1_700_000_000, 0)}
	d := &events.Dispatcher{Now: c.now, Backoff: time.Second, Sinks: map[string]func(context.Context, identity.Event) error{"hook": sink}}
	d.Use(&memory.Outbox{})
	ctx := context.Background()
	d.Events(ctx, identity.Event{Type: identity.EventUserCreated, Actor: kernel.Principal{Kind: kernel.User, ID: "root"}, User: "ana"})
	for range 2 {
		if _, err := d.Drain(ctx); err != nil {
			t.Fatal(err)
		}
		c.add(time.Second)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(ids) != 2 || ids[0] == "" || ids[0] != ids[1] {
		t.Fatalf("webhook ids %v; want one id on both attempts", ids)
	}
}

func TestASETSurvivesAJSONRoundTripOfItsAmr(t *testing.T) {
	_, claims, ok := events.SETEvent(identity.Event{Type: identity.EventSignInSucceeded, User: "ana", Data: map[string]any{"amr": []any{"pwd", "otp"}}})
	amr, _ := claims["amr"].([]string)
	if !ok || len(amr) != 2 || amr[1] != "otp" {
		t.Fatalf("claims %v", claims)
	}
}

func TestAnEntryForASinkThisReplicaDoesNotKnowWaitsForOneThatDoes(t *testing.T) {
	ob := &memory.Outbox{}
	now := time.Unix(1_800_000_000, 0)
	clock := func() time.Time { return now }
	if err := ob.Add(context.Background(), "fresh", identity.Event{Type: identity.EventUserCreated}); err != nil {
		t.Fatal(err)
	}
	now = time.Now().Add(time.Minute)
	old := &events.Dispatcher{Now: clock}
	old.Use(ob)
	if _, err := old.Drain(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, dead, _ := ob.Backlog(context.Background()); dead != 0 {
		t.Fatal("an old replica gave up an entry of a sink only the new one has")
	}
	now = now.Add(time.Hour)
	got := 0
	fresh := &events.Dispatcher{Now: clock, Sinks: map[string]func(context.Context, identity.Event) error{"fresh": func(context.Context, identity.Event) error { got++; return nil }}}
	fresh.Use(ob)
	if n, err := fresh.Drain(context.Background()); err != nil || n != 1 || got != 1 {
		t.Fatalf("delivered %d, sink saw %d, %v", n, got, err)
	}
}

func TestASinkThatHangsHoldsUpNeitherTheOthersNorEntriesPastTheLease(t *testing.T) {
	ob := &memory.Outbox{}
	for range 5 {
		for _, sink := range []string{"slow", "quick"} {
			if err := ob.Add(context.Background(), sink, identity.Event{Type: identity.EventUserCreated}); err != nil {
				t.Fatal(err)
			}
		}
	}
	var slow, quick atomic.Int64
	d := &events.Dispatcher{Lease: 150 * time.Millisecond, Batch: 100, Sinks: map[string]func(context.Context, identity.Event) error{
		"slow": func(ctx context.Context, _ identity.Event) error {
			slow.Add(1)
			<-ctx.Done()
			return ctx.Err()
		},
		"quick": func(context.Context, identity.Event) error { quick.Add(1); return nil },
	}}
	d.Use(ob)
	if n, err := d.Drain(context.Background()); err != nil || n != 5 {
		t.Fatalf("delivered %d %v, want the quick sink's 5", n, err)
	}
	if quick.Load() != 5 || slow.Load() != 1 {
		t.Fatalf("quick took %d, slow was asked %d times within one lease, want 5 and 1", quick.Load(), slow.Load())
	}
}
