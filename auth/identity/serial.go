package identity

import (
	"context"
	"sync"
)

// Serializer runs fn alone among every process that shares the store, for the change named
// key; a check and the write it guards, such as keeping one administrator, run inside fn.
type Serializer interface {
	Serialize(ctx context.Context, key string, fn func(context.Context) error) error
}

// ProcessSerializer is a Serializer for one process: a mutex per key. Inside a unit of work the
// mutex is held until the unit ends, so no other change sees the state before it commits.
type ProcessSerializer struct{ locks sync.Map }

type processHeld struct {
	p   *ProcessSerializer
	key string
}

func (p *ProcessSerializer) Serialize(ctx context.Context, key string, fn func(context.Context) error) error {
	held, u := processHeld{p, key}, unitOf(ctx)
	if u.holds(held) {
		return fn(ctx)
	}
	v, _ := p.locks.LoadOrStore(key, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	if !u.keep(held, mu.Unlock) {
		defer mu.Unlock()
	}
	return fn(ctx)
}

var processSerial ProcessSerializer

type heldKey struct{ key string }

// Serialized runs fn through s for key, or through a process-wide lock when s is nil. A call
// made from inside fn with the same key runs at once rather than waiting on itself.
func Serialized(ctx context.Context, s Serializer, key string, fn func(context.Context) error) error {
	if ctx.Value(heldKey{key}) != nil {
		return fn(ctx)
	}
	if s == nil {
		s = &processSerial
	}
	return s.Serialize(ctx, key, func(ctx context.Context) error {
		return fn(context.WithValue(ctx, heldKey{key}, true))
	})
}
