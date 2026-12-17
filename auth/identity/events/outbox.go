package events

import (
	"github.com/tradalab/scorix/auth/identity"

	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/tradalab/scorix/observe"
)

// Dispatcher delivers events to Sinks through an Outbox, at least once. Events writes one entry
// per sink in the caller's path; Run delivers them. Before Use, events go through an EventQueue.
type Dispatcher struct {
	Sinks map[string]func(ctx context.Context, e identity.Event) error
	// Accept, when it holds a func for a sink, keeps only the events it returns true for.
	Accept      map[string]func(identity.Event) bool
	Every       time.Duration
	Lease       time.Duration
	Backoff     time.Duration
	MaxBackoff  time.Duration
	MaxAttempts int
	Batch       int
	Now         func() time.Time

	mu     sync.RWMutex
	outbox identity.Outbox
	queue  *EventQueue
	wake   chan struct{}
	once   sync.Once
}

func orDefault[T int | time.Duration](v, d T) T {
	if v > 0 {
		return v
	}
	return d
}

func (d *Dispatcher) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

func (d *Dispatcher) init() {
	d.once.Do(func() { d.wake = make(chan struct{}, 1) })
}

// Use makes o the Outbox Events writes to and Run reads from.
func (d *Dispatcher) Use(o identity.Outbox) {
	d.mu.Lock()
	d.outbox = o
	d.mu.Unlock()
	d.poke()
}

func (d *Dispatcher) store() identity.Outbox {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.outbox
}

func (d *Dispatcher) poke() {
	d.init()
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

// Events writes e once per sink. Inside a unit of work (Atomic) on the outbox's database the
// entries commit or roll back with the change, and a failed write rolls the unit back; outside
// one a failed write loses the event for that sink, logged and counted as dropped.
func (d *Dispatcher) Events(ctx context.Context, e identity.Event) {
	o := d.store()
	if o == nil {
		identity.AfterCommit(ctx, func(ctx context.Context) { d.fallback().Send(ctx, e) })
		return
	}
	for _, name := range slices.Sorted(maps.Keys(d.Sinks)) {
		if accept := d.Accept[name]; accept != nil && !accept(e) {
			continue
		}
		err := o.Add(ctx, name, e)
		if err == nil {
			continue
		}
		if identity.Abort(ctx, fmt.Errorf("identity: write %s for sink %s to the outbox: %w", e.Type, name, err)) {
			return
		}
		observe.Log(ctx).Warn("identity: an event was not written to the outbox", "type", e.Type, "sink", name, "err", err)
		dropped(ctx, "outbox_write")
	}
	identity.AfterCommit(ctx, func(context.Context) { d.poke() })
}

func (d *Dispatcher) fallback() *EventQueue {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.queue == nil {
		d.queue = NewEventQueue(0, 1, func(ctx context.Context, e identity.Event) {
			for _, name := range slices.Sorted(maps.Keys(d.Sinks)) {
				if accept := d.Accept[name]; accept != nil && !accept(e) {
					continue
				}
				if err := d.Sinks[name](ctx, e); err != nil {
					observe.Log(ctx).Warn("identity: deliver event", "type", e.Type, "sink", name, "err", err)
				}
			}
		})
	}
	return d.queue
}

// Close waits, until ctx ends, for the events sent before Use to be delivered.
func (d *Dispatcher) Close(ctx context.Context) error {
	d.mu.Lock()
	q := d.queue
	d.mu.Unlock()
	if q == nil {
		return nil
	}
	return q.Close(ctx)
}

// Run delivers due entries every Every (default 5s) and right after Events writes, until ctx ends.
func (d *Dispatcher) Run(ctx context.Context) {
	d.init()
	t := time.NewTicker(orDefault(d.Every, defaultOutboxEvery))
	defer t.Stop()
	for {
		if _, err := d.Drain(ctx); err != nil && ctx.Err() == nil {
			observe.Log(ctx).Warn("identity: delivering the outbox failed", "err", err)
		}
		d.reportBacklog(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-d.wake:
		}
	}
}

func (d *Dispatcher) reportBacklog(ctx context.Context) {
	b, ok := d.store().(OutboxBacklog)
	if !ok || ctx.Err() != nil {
		return
	}
	waiting, dead, err := b.Backlog(ctx)
	if err != nil {
		return
	}
	observe.Gauge(ctx, identity.MetricOutboxBacklog, int64(waiting))
	observe.Gauge(ctx, identity.MetricOutboxDead, int64(dead))
}

// Drain delivers the entries due now, batch by batch, and returns how many were delivered.
func (d *Dispatcher) Drain(ctx context.Context) (int, error) {
	o := d.store()
	if o == nil {
		return 0, nil
	}
	batch := orDefault(d.Batch, defaultOutboxBatch)
	lease := orDefault(d.Lease, defaultOutboxLease)
	delivered := 0
	for ctx.Err() == nil {
		es, err := o.Claim(ctx, d.now(), lease, batch)
		if err != nil {
			return delivered, err
		}
		n, err := d.deliverBatch(ctx, o, es, time.Now().Add(lease))
		delivered += n
		if err != nil {
			return delivered, err
		}
		if len(es) < batch {
			break
		}
	}
	return delivered, ctx.Err()
}

func (d *Dispatcher) deliverBatch(ctx context.Context, o identity.Outbox, es []identity.OutboxEntry, until time.Time) (int, error) {
	bySink := map[string][]identity.OutboxEntry{}
	for _, e := range es {
		bySink[e.Sink] = append(bySink[e.Sink], e)
	}
	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		delivered int
		failed    error
	)
	for _, mine := range bySink {
		wg.Go(func() {
			for _, e := range mine {
				if !time.Now().Before(until) {
					return
				}
				ok, err := d.deliver(ctx, o, e, until)
				mu.Lock()
				if ok {
					delivered++
				}
				failed = errors.Join(failed, err)
				mu.Unlock()
				if err != nil {
					return
				}
			}
		})
	}
	wg.Wait()
	return delivered, failed
}

func (d *Dispatcher) sink(name string) func(context.Context, identity.Event) error {
	if sink := d.Sinks[name]; sink != nil {
		return sink
	}
	return func(context.Context, identity.Event) error { return fmt.Errorf("no sink is named %q here", name) }
}

func (d *Dispatcher) deliver(ctx context.Context, o identity.Outbox, e identity.OutboxEntry, until time.Time) (bool, error) {
	sink := d.sink(e.Sink)
	sctx, cancel := context.WithDeadline(withDeliveryID(ctx, e.DeliveryID), until)
	err := sink(sctx, e.Event)
	cancel()
	if err == nil {
		return true, o.Delivered(ctx, e.ID)
	}
	if ctx.Err() != nil {
		return false, errors.Join(err, ctx.Err())
	}
	attempts := e.Attempts + 1
	var next time.Time
	if attempts < orDefault(d.MaxAttempts, defaultOutboxMaxAttempts) {
		wait, limit := orDefault(d.Backoff, defaultOutboxBackoff), orDefault(d.MaxBackoff, defaultOutboxMaxBackoff)
		for i := 1; i < attempts && wait < limit; i++ {
			wait *= 2
		}
		next = d.now().Add(min(wait, limit))
	} else {
		observe.Log(ctx).Warn("identity: an outbox event is given up", "type", e.Event.Type, "sink", e.Sink, "attempts", attempts, "err", err)
	}
	return false, o.Retry(ctx, e.ID, next, err.Error())
}

type deliveryIDKey struct{}

func withDeliveryID(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return context.WithValue(ctx, deliveryIDKey{}, id)
}

func deliveryID(ctx context.Context) string {
	id, _ := ctx.Value(deliveryIDKey{}).(string)
	return id
}

const (
	defaultOutboxEvery       = 5 * time.Second
	defaultOutboxLease       = time.Minute
	defaultOutboxBackoff     = 10 * time.Second
	defaultOutboxMaxBackoff  = time.Hour
	defaultOutboxMaxAttempts = 20
	defaultOutboxBatch       = 100
)
