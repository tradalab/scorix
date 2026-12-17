package memory

import (
	"github.com/tradalab/scorix/auth/identity"

	"context"
	"sync"
)

// Bus is a Bus inside one process, enough for a single replica.
type Bus struct {
	mu   sync.RWMutex
	next int
	subs map[int]func(kind, id string)
}

func NewBus() *Bus { return &Bus{subs: map[int]func(kind, id string){}} }

func (b *Bus) Publish(ctx context.Context, kind, id string) error {
	identity.AfterCommit(ctx, func(context.Context) { b.publish(kind, id) })
	return nil
}

func (b *Bus) publish(kind, id string) {
	b.mu.RLock()
	fns := make([]func(kind, id string), 0, len(b.subs))
	for _, fn := range b.subs {
		fns = append(fns, fn)
	}
	b.mu.RUnlock()
	for _, fn := range fns {
		fn(kind, id)
	}
}

func (b *Bus) Subscribe(fn func(kind, id string)) (stop func()) {
	b.mu.Lock()
	id := b.next
	b.next++
	b.subs[id] = fn
	b.mu.Unlock()
	return func() {
		b.mu.Lock()
		delete(b.subs, id)
		b.mu.Unlock()
	}
}

var _ identity.Bus = (*Bus)(nil)
