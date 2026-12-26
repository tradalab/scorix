package redis

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func replicas(t *testing.T, lease time.Duration, n int) []*InFlight {
	t.Helper()
	cfg := server(t)
	prefix := t.Name() + time.Now().Format(time.RFC3339Nano) + ":"
	var out []*InFlight
	for range n {
		c, err := Open(context.Background(), cfg, "")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		g := NewInFlight(c, prefix)
		g.lease = lease
		out = append(out, g)
	}
	return out
}

func acquire(t *testing.T, g *InFlight) (func(), bool) {
	t.Helper()
	release, ok, err := g.Acquire(context.Background(), "k", 1)
	if err != nil {
		t.Fatal(err)
	}
	return release, ok
}

func TestReplicasShareOneCountOfRunningCalls(t *testing.T) {
	all := replicas(t, holdLease, 4)
	var passed atomic.Int32
	var wg sync.WaitGroup
	releases := make(chan func(), 40)
	for _, g := range all {
		wg.Go(func() {
			for range 10 {
				release, ok, err := g.Acquire(context.Background(), "k", 7)
				if err != nil {
					t.Error(err)
				}
				if ok {
					passed.Add(1)
					releases <- release
				}
			}
		})
	}
	wg.Wait()
	close(releases)
	if passed.Load() != 7 {
		t.Errorf("%d of 40 calls run at once under a cap of 7", passed.Load())
	}
	for release := range releases {
		release()
	}
	if n, _ := all[0].c.Exists(context.Background(), all[0].prefix+"k").Result(); n != 0 {
		t.Error("the count stays in Redis after every call ended")
	}
}

func TestALongCallKeepsItsPlacePastTheLeaseAndADeadReplicaLosesIt(t *testing.T) {
	const lease = 600 * time.Millisecond
	two := replicas(t, lease, 2)
	release, ok := acquire(t, two[0])
	if !ok {
		t.Fatal("the first call was refused")
	}
	time.Sleep(2 * lease)
	if _, ok := acquire(t, two[1]); ok {
		t.Fatal("a call still running lost its place when its first lease ran out")
	}
	release()
	if _, ok := acquire(t, two[0]); !ok {
		t.Fatal("the place was not given back")
	}
	_ = two[0].c.Close()
	time.Sleep(2 * lease)
	release, ok = acquire(t, two[1])
	if !ok {
		t.Fatal("a replica that is gone still holds its place")
	}
	release()
}

func TestReleasingAfterTheCallWasCancelledStillGivesThePlaceBack(t *testing.T) {
	g := replicas(t, holdLease, 1)[0]
	ctx, cancel := context.WithCancel(context.Background())
	release, ok, err := g.Acquire(ctx, "k", 1)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	cancel()
	release()
	release, ok = acquire(t, g)
	if !ok {
		t.Fatal("the cancelled call still holds its place")
	}
	release()
}

func TestAnInFlightWhoseServerIsGoneFailsInsteadOfLettingThrough(t *testing.T) {
	c, err := Open(context.Background(), Config{Host: "127.0.0.1:1", Timeout: 200 * time.Millisecond}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if _, ok, err := NewInFlight(c, "x:").Acquire(context.Background(), "k", 1); err == nil || ok {
		t.Errorf("ok %v, err %v from a server that is not there", ok, err)
	}
}
