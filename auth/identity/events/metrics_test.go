package events_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/events"
	"github.com/tradalab/scorix/auth/identity/memory"
	"github.com/tradalab/scorix/observe"
)

type countingMetrics struct {
	mu  sync.Mutex
	got map[string]int64
}

func newMetrics() (*countingMetrics, context.Context) {
	m := &countingMetrics{got: map[string]int64{}}
	return m, observe.WithMetrics(context.Background(), m)
}

func (m *countingMetrics) key(name string, labels []observe.Label) string {
	k := name
	for _, l := range labels {
		k += " " + l.Key + "=" + l.Value
	}
	return k
}

func (m *countingMetrics) Add(_ context.Context, name string, delta int64, labels ...observe.Label) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.got[m.key(name, labels)] += delta
}

func (m *countingMetrics) Set(_ context.Context, name string, value int64, labels ...observe.Label) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.got[m.key(name, labels)] = value
}

func (m *countingMetrics) value(key string) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.got[key]
}

func TestSignInsAreCountedByResultAndMethodAndRevocationsByReason(t *testing.T) {
	m, ctx := newMetrics()
	for _, e := range []identity.Event{
		{Type: identity.EventSignInSucceeded, Data: map[string]any{"amr": []string{"pwd", "otp"}}},
		{Type: identity.EventSignInSucceeded, Data: map[string]any{"amr": []string{"pwd"}, "source": "oidc:https://idp.example"}},
		{Type: identity.EventSignInFailed, Data: map[string]any{"factor": "passkey"}},
		{Type: identity.EventSignInFailed, Data: map[string]any{"login": "ana"}},
		{Type: identity.EventSignInThrottled, Data: map[string]any{"factor": "magic"}},
		{Type: identity.EventSessionRevoked, Data: map[string]any{"reason": "logout"}},
		{Type: identity.EventUserCreated},
	} {
		events.CountEvent(ctx, e)
	}
	for key, want := range map[string]int64{
		"scorix.auth.signins result=succeeded method=pwd+otp": 1,
		"scorix.auth.signins result=succeeded method=oidc":    1,
		"scorix.auth.signins result=failed method=passkey":    1,
		"scorix.auth.signins result=failed method=password":   1,
		"scorix.auth.signins result=throttled method=magic":   1,
		"scorix.auth.sessions.revoked reason=logout":          1,
	} {
		if got := m.value(key); got != want {
			t.Errorf("%s = %d, want %d; all: %v", key, got, want, m.got)
		}
	}
	if len(m.got) != 6 {
		t.Errorf("counted %v; a user.created counts nothing", m.got)
	}
}

func TestAThrottledAttemptIsCountedByScope(t *testing.T) {
	m, ctx := newMetrics()
	th := &identity.Throttler{Creds: memory.NewUsers()}
	key := identity.AccountKey("ana")
	for range 10 {
		if err := th.Fail(ctx, key); err != nil {
			t.Fatal(err)
		}
	}
	wait, err := th.Allow(ctx, key)
	if err != nil || wait <= 0 {
		t.Fatalf("ten failures let ana try now: %v %v", wait, err)
	}
	if got := m.value("scorix.auth.throttle.hits scope=account"); got != 1 {
		t.Fatalf("throttle hits = %v", m.got)
	}
}

func TestADroppedEventIsCountedWithWhyItWasDropped(t *testing.T) {
	m, ctx := newMetrics()
	block := make(chan struct{})
	q := events.NewEventQueue(1, 1, func(context.Context, identity.Event) { <-block })
	for range 5 {
		q.Send(ctx, identity.Event{Type: identity.EventUserCreated})
	}
	close(block)
	if err := q.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	q.Send(ctx, identity.Event{Type: identity.EventUserCreated})
	if full, closed := m.value("scorix.auth.events.dropped reason=queue_full"), m.value("scorix.auth.events.dropped reason=closed"); full < 1 || closed != 1 || full+closed != q.Dropped() {
		t.Fatalf("dropped full %d closed %d, queue says %d", full, closed, q.Dropped())
	}

	d := &events.Dispatcher{Sinks: map[string]func(context.Context, identity.Event) error{"hook": func(context.Context, identity.Event) error { return nil }}}
	d.Use(refusingOutbox{&memory.Outbox{}})
	d.Events(ctx, identity.Event{Type: identity.EventUserCreated})
	if got := m.value("scorix.auth.events.dropped reason=outbox_write"); got != 1 {
		t.Fatalf("an event the outbox refused outside a unit was counted %d times", got)
	}
}

type refusingOutbox struct{ *memory.Outbox }

func (refusingOutbox) Add(context.Context, string, identity.Event) error {
	return errors.New("disk full")
}

func TestTheDispatcherReportsTheOutboxBacklog(t *testing.T) {
	m, ctx := newMetrics()
	o := &memory.Outbox{}
	failing := func(context.Context, identity.Event) error { return errors.New("receiver down") }
	d := &events.Dispatcher{Sinks: map[string]func(context.Context, identity.Event) error{"hook": failing}, Every: time.Hour, MaxAttempts: 1}
	d.Use(o)
	for range 3 {
		d.Events(ctx, identity.Event{Type: identity.EventUserCreated})
	}
	if err := o.Add(ctx, "gone", identity.Event{Type: identity.EventUserCreated}); err != nil {
		t.Fatal(err)
	}
	run, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { d.Run(run); close(done) }()
	deadline := time.Now().Add(3 * time.Second)
	for m.value("scorix.auth.outbox.dead") != 4 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	stop()
	<-done
	if waiting, dead := m.value("scorix.auth.outbox.backlog"), m.value("scorix.auth.outbox.dead"); waiting != 0 || dead != 4 {
		t.Fatalf("backlog %d, dead %d; want every entry given up after its one attempt", waiting, dead)
	}
}
