package authz

import (
	"context"
	"sync"
	"testing"

	"github.com/tradalab/scorix/kernel"
)

type gatedEngine struct {
	mu      sync.Mutex
	allow   bool
	entered chan struct{}
	release chan struct{}
	calls   int
}

func (g *gatedEngine) Check(context.Context, Request) (Decision, error) {
	g.mu.Lock()
	g.calls++
	first, allow := g.calls == 1, g.allow
	g.mu.Unlock()
	if first {
		close(g.entered)
		<-g.release
	}
	return Decision{Allow: allow}, nil
}

func TestADecisionTakenBeforeAForgetIsNotCachedAfterIt(t *testing.T) {
	g := &gatedEngine{allow: true, entered: make(chan struct{}), release: make(chan struct{})}
	a := New(g, Options{})
	ctx := context.Background()
	res := kernel.Resource{Type: "connection", ID: "a"}
	done := make(chan error, 1)
	go func() { done <- a.AllowOn(ctx, ana, "conn.read", res) }()
	<-g.entered
	g.mu.Lock()
	g.allow = false
	g.mu.Unlock()
	a.Forget()
	close(g.release)
	if err := <-done; err != nil {
		t.Fatalf("the call in flight: %v", err)
	}
	if err := a.AllowOn(ctx, ana, "conn.read", res); err == nil {
		t.Fatal("an allow decided before the revoke outlived Forget in the cache")
	}
}
