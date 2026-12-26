package redis

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestReplicasShareOneCount(t *testing.T) {
	cfg := server(t)
	ctx := context.Background()
	prefix := t.Name() + time.Now().Format(time.RFC3339Nano) + ":"
	var passed atomic.Int32
	var wg sync.WaitGroup
	for range 4 {
		c, err := Open(ctx, cfg, "")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		replica := NewLimiter(c, prefix)
		wg.Go(func() {
			for range 10 {
				wait, err := replica.Take(ctx, "ana", 10, time.Hour)
				if err != nil {
					t.Error(err)
				}
				if wait == 0 {
					passed.Add(1)
				}
			}
		})
	}
	wg.Wait()
	if passed.Load() != 10 {
		t.Errorf("%d of 40 calls passed a rate of 10", passed.Load())
	}
}

func TestACallPassesAfterTheWaitItWasNamedAndItsKeyExpires(t *testing.T) {
	cfg := server(t)
	ctx := context.Background()
	c, err := Open(ctx, cfg, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	prefix := t.Name() + time.Now().Format(time.RFC3339Nano) + ":"
	l := NewLimiter(c, prefix)
	_, _ = l.Take(ctx, "k", 1, 300*time.Millisecond)
	wait, err := l.Take(ctx, "k", 1, 300*time.Millisecond)
	if err != nil || wait <= 0 || wait > 300*time.Millisecond {
		t.Fatalf("second call: %v %v", wait, err)
	}
	time.Sleep(wait)
	if again, err := l.Take(ctx, "k", 1, 300*time.Millisecond); err != nil || again != 0 {
		t.Errorf("after the wait: %v %v", again, err)
	}
	time.Sleep(400 * time.Millisecond)
	if n, _ := c.Exists(ctx, prefix+"k").Result(); n != 0 {
		t.Error("a key nobody uses stays in Redis")
	}
}

func TestALimiterWhoseServerIsGoneFailsInsteadOfLettingThrough(t *testing.T) {
	c, err := Open(context.Background(), Config{Host: "127.0.0.1:1", Timeout: 200 * time.Millisecond}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if _, err := NewLimiter(c, "x:").Take(context.Background(), "k", 1, time.Second); err == nil {
		t.Error("no error from a server that is not there")
	}
}
