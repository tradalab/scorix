package auth

import (
	"context"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

func stableGoroutines() int {
	last, same := -1, 0
	for same < 5 {
		time.Sleep(10 * time.Millisecond)
		n := runtime.NumGoroutine()
		if n == last {
			same++
		} else {
			last, same = n, 0
		}
	}
	return last
}

func settledGoroutines(t *testing.T, atMost int) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		runtime.GC()
		n := runtime.NumGoroutine()
		if n <= atMost || time.Now().After(deadline) {
			return n
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestCloseWaitsForBackgroundWorkToStop(t *testing.T) {
	t.Run("sweeps and a mail in flight", func(t *testing.T) {
		u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
		baseline := stableGoroutines()
		m := &Module{a: u.appAuth}
		if err := m.Serve(context.Background(), "127.0.0.1:0"); err != nil {
			t.Fatal(err)
		}
		var mailed atomic.Bool
		u.bg.detach(t.Context(), func(context.Context) {
			time.Sleep(200 * time.Millisecond)
			mailed.Store(true)
		})
		if n := runtime.NumGoroutine(); n < baseline+5 {
			t.Fatalf("%d goroutines after Serve and a mail, from %d; the work did not start", n, baseline)
		}
		u.stopModules()
		if !mailed.Load() {
			t.Fatal("Close returned before the mail in flight finished")
		}
		if n := settledGoroutines(t, baseline); n > baseline {
			t.Fatalf("%d goroutines after Close, from %d before Serve; background work outlived the module", n, baseline)
		}
	})
	t.Run("a stuck mail is cut off after the grace", func(t *testing.T) {
		var b background
		var cut atomic.Bool
		b.detach(context.Background(), func(ctx context.Context) {
			<-ctx.Done()
			cut.Store(true)
		})
		start := time.Now()
		b.close(50*time.Millisecond, time.Second)
		if !cut.Load() || time.Since(start) > time.Second {
			t.Fatalf("a stuck mail: cut %v after %v; want it cut soon after the grace", cut.Load(), time.Since(start))
		}
		ran := false
		b.detach(context.Background(), func(context.Context) { ran = true })
		b.close(time.Second, time.Second)
		if ran {
			t.Fatal("work started after close ran")
		}
	})
}
