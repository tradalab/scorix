package events

import (
	"errors"
	"io"

	"github.com/tradalab/scorix/auth/identity"

	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tradalab/scorix/observe"
	"github.com/tradalab/scorix/webhook"
)

type queued struct {
	ctx context.Context
	e   identity.Event
}

// EventQueue delivers events to Sink on its own goroutines, at most Size waiting. Send never
// blocks: an event that finds the queue full or closed is dropped and counted.
type EventQueue struct {
	sink    func(ctx context.Context, e identity.Event)
	ch      chan queued
	stop    context.Context
	abort   context.CancelFunc
	wg      sync.WaitGroup
	mu      sync.RWMutex
	closed  bool
	dropped atomic.Int64
}

// NewEventQueue starts workers goroutines feeding sink from a queue of size; zero or less is 256
// and 1.
func NewEventQueue(size, workers int, sink func(ctx context.Context, e identity.Event)) *EventQueue {
	if size <= 0 {
		size = 256
	}
	if workers <= 0 {
		workers = 1
	}
	q := &EventQueue{sink: sink, ch: make(chan queued, size)}
	q.stop, q.abort = context.WithCancel(context.Background())
	for range workers {
		q.wg.Go(func() {
			for it := range q.ch {
				q.deliver(it)
			}
		})
	}
	return q
}

func (q *EventQueue) deliver(it queued) {
	if q.stop.Err() != nil {
		q.dropped.Add(1)
		dropped(it.ctx, "closed")
		return
	}
	ctx, cancel := context.WithCancel(it.ctx)
	defer cancel()
	defer context.AfterFunc(q.stop, cancel)()
	q.sink(ctx, it.e)
}

// Send queues e for delivery with ctx's values but not its cancellation.
func (q *EventQueue) Send(ctx context.Context, e identity.Event) {
	q.mu.RLock()
	defer q.mu.RUnlock()
	if q.closed {
		q.dropped.Add(1)
		dropped(ctx, "closed")
		return
	}
	select {
	case q.ch <- queued{context.WithoutCancel(ctx), e}:
	default:
		q.dropped.Add(1)
		dropped(ctx, "queue_full")
	}
}

// Dropped is how many events Send has dropped.
func (q *EventQueue) Dropped() int64 { return q.dropped.Load() }

// Close stops taking events and waits until the queued ones are delivered or ctx ends; then the
// delivery in flight is cancelled and the events still queued are dropped.
func (q *EventQueue) Close(ctx context.Context) error {
	q.mu.Lock()
	if !q.closed {
		q.closed = true
		close(q.ch)
	}
	q.mu.Unlock()
	done := make(chan struct{})
	go func() {
		q.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		q.abort()
		return nil
	case <-ctx.Done():
		q.abort()
		return ctx.Err()
	}
}

// WebhookSender posts events to URL as Standard Webhooks signed with Secret. A delivery that
// fails with a network error, a 408, a 429 or a 5xx is tried again, Attempts times in all
// (default 3), waiting Backoff (default 1s) doubled each time; one webhook-id covers them all.
type WebhookSender struct {
	URL      string
	Secret   []byte
	Client   *http.Client
	Attempts int
	Backoff  time.Duration
	Now      func() time.Time
}

// Payload is the JSON body WebhookSender posts for e.
func Payload(e identity.Event) ([]byte, error) {
	data := map[string]any{}
	for k, v := range e.Data {
		data[k] = v
	}
	if e.User != "" {
		data["user"] = e.User
	}
	if e.Actor.Kind != "" {
		data["actor"] = map[string]string{"kind": string(e.Actor.Kind), "id": e.Actor.ID}
	}
	return json.Marshal(webhookPayload{Type: e.Type, Timestamp: e.At.UTC(), Data: data})
}

func (s *WebhookSender) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Send delivers e, retrying as WebhookSender says, and returns the last failure.
func (s *WebhookSender) Send(ctx context.Context, e identity.Event) error {
	body, err := Payload(e)
	if err != nil {
		return fmt.Errorf("identity: webhook payload: %w", err)
	}
	id := deliveryID(ctx)
	if id == "" {
		id = identity.NewDeliveryID()
	}
	id = "msg_" + id
	return retried(ctx, s.Attempts, s.Backoff, func() (bool, error) {
		return s.post(ctx, id, body)
	})
}

func (s *WebhookSender) post(ctx context.Context, id string, body []byte) (retry bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.URL, bytes.NewReader(body))
	if err != nil {
		return false, fmt.Errorf("identity: webhook: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	webhook.Sign(req.Header, id, s.now(), body, s.Secret)
	return pushed(ctx, s.Client, req, "webhook")
}

// WebhookSink is a Hooks.Durable sink posting each event to url signed with secret, a whsec_
// string, once per call; the Dispatcher retries and keeps the webhook-id across retries.
func WebhookSink(url, secret string) (func(ctx context.Context, e identity.Event) error, error) {
	key, err := webhook.ParseSecret(secret)
	if err != nil {
		return nil, err
	}
	s := &WebhookSender{URL: url, Secret: key, Client: &http.Client{Timeout: 10 * time.Second}, Attempts: 1}
	return s.Send, nil
}

// WebhookEvents is an Events sink that posts each event to url signed with secret, a whsec_
// string; failures are logged. Put it behind an EventQueue so a slow receiver blocks no one.
func WebhookEvents(url, secret string) (func(ctx context.Context, e identity.Event), error) {
	key, err := webhook.ParseSecret(secret)
	if err != nil {
		return nil, err
	}
	s := &WebhookSender{URL: url, Secret: key, Client: &http.Client{Timeout: 10 * time.Second}}
	return func(ctx context.Context, e identity.Event) {
		if err := s.Send(ctx, e); err != nil {
			observe.Log(ctx).Warn("identity: deliver event", "type", e.Type, "err", err)
		}
	}, nil
}

type webhookPayload struct {
	Type      string         `json:"type"`
	Timestamp time.Time      `json:"timestamp"`
	Data      map[string]any `json:"data"`
}

func retried(ctx context.Context, attempts int, wait time.Duration, try func() (bool, error)) error {
	if attempts <= 0 {
		attempts = 3
	}
	if wait <= 0 {
		wait = time.Second
	}
	for i := 1; ; i++ {
		retry, err := try()
		if err == nil || !retry || i == attempts {
			return err
		}
		select {
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		case <-time.After(wait):
		}
		wait *= 2
	}
}

func pushed(ctx context.Context, client *http.Client, req *http.Request, what string) (retry bool, err error) {
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return ctx.Err() == nil, fmt.Errorf("identity: %s: %w", what, err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
	switch c := resp.StatusCode; {
	case c >= 200 && c < 300:
		return false, nil
	case c == http.StatusRequestTimeout, c == http.StatusTooManyRequests, c >= 500:
		return true, fmt.Errorf("identity: %s: %s answered %d", what, req.URL.Redacted(), c)
	default:
		return false, fmt.Errorf("identity: %s: %s answered %d", what, req.URL.Redacted(), c)
	}
}
