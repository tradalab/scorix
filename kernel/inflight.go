package kernel

import (
	"context"
	"sync"

	"github.com/tradalab/scorix/fault"
)

// Cap lets Calls of a procedure run at once for each Per.
type Cap struct {
	Calls int
	Per   RatePer
}

// InFlight counts the calls running now. Acquire takes a place under key while fewer than limit are
// held, and ok is false when none is left; whoever holds one calls release once.
// Share one InFlight between replicas to share the count.
type InFlight interface {
	Acquire(ctx context.Context, key string, limit int) (release func(), ok bool, err error)
}

type memoryInFlight struct {
	mu      sync.Mutex
	running map[string]int
}

// NewMemoryInFlight counts in this process only.
func NewMemoryInFlight() InFlight { return &memoryInFlight{running: map[string]int{}} }

func (g *memoryInFlight) Acquire(_ context.Context, key string, limit int) (func(), bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.running[key] >= limit {
		return nil, false, nil
	}
	g.running[key]++
	return func() { g.drop(key) }, true, nil
}

func (g *memoryInFlight) drop(key string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.running[key]--; g.running[key] <= 0 {
		delete(g.running, key)
	}
}

type fallbackInFlight struct {
	shared, local InFlight
	failed        func(error)
}

// FallbackInFlight counts in this process while shared fails, so losing its store loosens the caps
// instead of refusing every call. failed, when not nil, hears each error.
func FallbackInFlight(shared InFlight, failed func(error)) InFlight {
	return fallbackInFlight{shared: shared, local: NewMemoryInFlight(), failed: failed}
}

func (f fallbackInFlight) Acquire(ctx context.Context, key string, limit int) (func(), bool, error) {
	release, ok, err := f.shared.Acquire(ctx, key, limit)
	if err == nil {
		return release, ok, nil
	}
	if f.failed != nil {
		f.failed(err)
	}
	return f.local.Acquire(ctx, key, limit)
}

// Hold takes a place under each of r's Caps until release is called, once; a transport holds it
// while the handler runs. A refusal is fault.CodeOverloaded with detail retry_after and holds nothing.
func (r Rule) Hold(ctx context.Context, g InFlight, procedure string, p Principal) (release func(), err error) {
	var held []func()
	release = func() {
		for _, drop := range held {
			drop()
		}
	}
	for _, c := range r.Caps {
		drop, ok, err := g.Acquire(ctx, procedure+" "+string(c.Per)+" "+sharer(ctx, p, c.Per), c.Calls)
		if err != nil {
			release()
			return nil, fault.Errorf(fault.CodeUnavailable, "running calls cannot be counted right now: %v", err)
		}
		if !ok {
			release()
			return nil, fault.Errorf(fault.CodeOverloaded, "%d of these calls are already running; try again once one ends", c.Calls).With("retry_after", int64(1))
		}
		held = append(held, drop)
	}
	return release, nil
}
