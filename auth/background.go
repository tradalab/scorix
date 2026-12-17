package auth

import (
	"context"
	"sync"
	"time"

	"github.com/tradalab/scorix/logger"
)

const (
	closeGrace = 10 * time.Second
	closeAbort = 2 * time.Second
)

type background struct {
	mu     sync.Mutex
	wg     sync.WaitGroup
	stop   context.Context
	abort  context.CancelFunc
	sweeps []context.CancelFunc
	closed bool
}

func (b *background) init() {
	if b.stop == nil {
		b.stop, b.abort = context.WithCancel(context.Background())
	}
}

func (b *background) sweep(ctx context.Context, fn func(context.Context)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	b.sweeps = append(b.sweeps, cancel)
	b.wg.Go(func() { fn(ctx) })
}

func (b *background) detach(ctx context.Context, fn func(context.Context)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	b.init()
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(b.stop, cancel)
	b.wg.Go(func() {
		defer stop()
		defer cancel()
		fn(ctx)
	})
}

func (b *background) close(grace, abort time.Duration) {
	b.mu.Lock()
	b.closed = true
	b.init()
	for _, cancel := range b.sweeps {
		cancel()
	}
	b.mu.Unlock()
	done := make(chan struct{})
	go func() {
		b.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return
	case <-time.After(grace):
	}
	b.abort()
	select {
	case <-done:
	case <-time.After(abort):
		logger.Warn("scorix auth: background work was still running at close")
	}
}
