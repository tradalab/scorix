package events_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/events"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/webhook"
)

const whKey = "MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw"

func whSecret(t *testing.T) (string, []byte) {
	t.Helper()
	s := "whsec_" + base64.StdEncoding.EncodeToString([]byte(whKey))
	key, err := webhook.ParseSecret(s)
	if err != nil {
		t.Fatal(err)
	}
	return s, key
}

type received struct {
	id   string
	body []byte
	err  error
}

func receiver(t *testing.T, key []byte, statuses ...int) (*httptest.Server, func() []received) {
	t.Helper()
	var (
		mu  sync.Mutex
		got []received
	)
	v := webhook.Verifier{Source: "scorix", Secrets: [][]byte{key}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		err := v.Verify(r.Context(), r.Header, body)
		mu.Lock()
		got = append(got, received{r.Header.Get(webhook.HeaderID), body, err})
		n := len(got)
		mu.Unlock()
		status := http.StatusNoContent
		if n <= len(statuses) {
			status = statuses[n-1]
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []received {
		mu.Lock()
		defer mu.Unlock()
		return append([]received(nil), got...)
	}
}

var signedIn = identity.Event{
	Type:  identity.EventSignInSucceeded,
	Actor: kernel.Principal{Kind: kernel.User, ID: "ana"},
	User:  "ana",
	At:    time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC),
	Data:  map[string]any{"ip": "10.0.0.1"},
}

func TestWebhookEventsAreSignedTheStandardWebhooksWay(t *testing.T) {
	secret, key := whSecret(t)
	srv, got := receiver(t, key)
	send, err := events.WebhookEvents(srv.URL, secret)
	if err != nil {
		t.Fatal(err)
	}
	send(context.Background(), signedIn)
	all := got()
	if len(all) != 1 || all[0].err != nil || all[0].id == "" {
		t.Fatalf("received %+v, want one verified delivery", all)
	}
	var body struct {
		Type      string         `json:"type"`
		Timestamp time.Time      `json:"timestamp"`
		Data      map[string]any `json:"data"`
	}
	if err := json.Unmarshal(all[0].body, &body); err != nil {
		t.Fatal(err)
	}
	if body.Type != "signin.succeeded" || !body.Timestamp.Equal(signedIn.At) || body.Data["user"] != "ana" || body.Data["ip"] != "10.0.0.1" {
		t.Fatalf("body = %s", all[0].body)
	}
	if _, err := events.WebhookEvents(srv.URL, "not a secret"); err == nil {
		t.Fatal("WebhookEvents took a malformed secret")
	}
}

func TestAFailedWebhookIsRetriedUnderTheSameIDAndOnlyABoundedNumberOfTimes(t *testing.T) {
	_, key := whSecret(t)
	srv, got := receiver(t, key, http.StatusServiceUnavailable, http.StatusTooManyRequests)
	s := &events.WebhookSender{URL: srv.URL, Secret: key, Backoff: time.Millisecond}
	if err := s.Send(context.Background(), signedIn); err != nil {
		t.Fatalf("Send = %v, want success on the third attempt", err)
	}
	all := got()
	if len(all) != 3 || all[0].id != all[1].id || all[1].id != all[2].id {
		t.Fatalf("received %+v, want three attempts under one webhook-id", all)
	}

	srv, got = receiver(t, key, 500, 500, 500, 500, 500, 500)
	s = &events.WebhookSender{URL: srv.URL, Secret: key, Attempts: 4, Backoff: time.Millisecond}
	if err := s.Send(context.Background(), signedIn); err == nil {
		t.Fatal("Send to a receiver that always fails succeeded")
	}
	if n := len(got()); n != 4 {
		t.Fatalf("%d attempts, want 4", n)
	}

	srv, got = receiver(t, key, http.StatusBadRequest)
	s = &events.WebhookSender{URL: srv.URL, Secret: key, Backoff: time.Millisecond}
	if err := s.Send(context.Background(), signedIn); err == nil {
		t.Fatal("Send of a refused webhook succeeded")
	}
	if n := len(got()); n != 1 {
		t.Fatalf("a 400 was tried %d times, want 1", n)
	}
}

func TestTheEventQueueNeverBlocksAndCountsWhatItDrops(t *testing.T) {
	release := make(chan struct{})
	var delivered atomic.Int64
	q := events.NewEventQueue(2, 1, func(context.Context, identity.Event) {
		<-release
		delivered.Add(1)
	})
	done := make(chan struct{})
	go func() {
		for range 10 {
			q.Send(context.Background(), signedIn)
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Send blocked on a full queue")
	}
	close(release)
	if err := q.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if d, n := q.Dropped(), delivered.Load(); d+n != 10 || d < 7 {
		t.Fatalf("dropped %d, delivered %d, want 10 in all and at most 3 delivered", d, n)
	}
	q.Send(context.Background(), signedIn)
	if d, n := q.Dropped(), delivered.Load(); d+n != 11 {
		t.Fatalf("a Send after Close was neither dropped nor delivered: %d %d", d, n)
	}
}

func TestQueuedEventsOutliveTheCallersContext(t *testing.T) {
	var got atomic.Value
	q := events.NewEventQueue(4, 1, func(ctx context.Context, e identity.Event) { got.Store(ctx.Err() == nil) })
	ctx, cancel := context.WithCancel(context.Background())
	q.Send(ctx, signedIn)
	cancel()
	if err := q.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if ok, _ := got.Load().(bool); !ok {
		t.Fatal("the sink saw the caller's cancellation")
	}
}

func TestHooksEmitIsSafeWithoutASink(t *testing.T) {
	var h *identity.Hooks
	h.Emit(context.Background(), signedIn)
	var seen []string
	h = &identity.Hooks{Events: func(_ context.Context, e identity.Event) { seen = append(seen, e.Type) }}
	h.Emit(context.Background(), signedIn)
	if len(seen) != 1 || seen[0] != identity.EventSignInSucceeded {
		t.Fatalf("seen = %v", seen)
	}
}

func TestClosingTheEventQueueCancelsDeliveriesOnceItsContextEnds(t *testing.T) {
	cancelled := make(chan struct{})
	q := events.NewEventQueue(4, 1, func(ctx context.Context, _ identity.Event) {
		<-ctx.Done()
		close(cancelled)
	})
	q.Send(context.Background(), signedIn)
	q.Send(context.Background(), signedIn)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := q.Close(ctx); err == nil {
		t.Fatal("Close returned before the stuck delivery ended")
	}
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("the delivery in flight was not cancelled after Close gave up")
	}
	if err := q.Close(context.Background()); err != nil {
		t.Fatalf("a second Close = %v, want the workers gone", err)
	}
	if d := q.Dropped(); d != 1 {
		t.Fatalf("dropped %d, want the 1 event still queued", d)
	}
}
