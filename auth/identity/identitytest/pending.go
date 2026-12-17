package identitytest

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/tradalab/scorix/auth/identity"
)

// PendingBackend opens a fresh empty PendingStore for each test; Again opens a second instance on
// the same data, as another replica would, or returns the first for a store in memory.
type PendingBackend struct {
	New func(t *testing.T) (first identity.PendingStore, again func() identity.PendingStore)
	// Bulk, when set, fills kind with n live entries faster than n Puts.
	Bulk func(t *testing.T, kind string, n int, expires time.Time)
}

// RunPending runs the pending sign-in step suite against b.
func RunPending(t *testing.T, b PendingBackend) {
	tests := map[string]func(*testing.T, PendingBackend){
		"TestAPendingStepComesBackUntilItExpires":                    testPendingRoundTrip,
		"TestAnExpiredPendingStepIsInvisibleAndDroppedByTheNextPut":  testPendingExpiry,
		"TestOneAddressPastTheCapLosesItsOldestStep":                 testPendingPerIP,
		"TestAFullKindRefusesAStepWithoutEvictAndDropsItsOldestWith": testPendingLimit,
		"TestTakeHandsAStepToOnlyOneOfTwoReplicas":                   testPendingTakeOnce,
		"TestFailCountsEveryConcurrentAttempt":                       testPendingFail,
		"TestPuttingTheSameKeyAgainReplacesItWithoutEvicting":        testPendingReplace,
	}
	names := make([]string, 0, len(tests))
	for name := range tests {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		t.Run(name, func(t *testing.T) { tests[name](t, b) })
	}
}

func putPending(t *testing.T, s identity.PendingStore, p identity.Pending) {
	t.Helper()
	if err := s.Put(context.Background(), p); err != nil {
		t.Fatal(err)
	}
}

func testPendingRoundTrip(t *testing.T, b PendingBackend) {
	ctx := context.Background()
	s, _ := b.New(t)
	now := time.Now()
	putPending(t, s, identity.Pending{Kind: "oidc", Key: "k", IP: "192.0.2.1", Value: []byte(`{"a":1}`), Expires: now.Add(time.Minute)})
	got, err := s.Get(ctx, "oidc", "k", now)
	if err != nil || string(got.Value) != `{"a":1}` || got.IP != "192.0.2.1" || got.Attempts != 0 {
		t.Fatalf("got %+v, %v", got, err)
	}
	if _, err := s.Get(ctx, "local", "k", now); !errors.Is(err, identity.ErrNoPending) {
		t.Fatalf("another kind sees the step: %v", err)
	}
	if _, err := s.Get(ctx, "oidc", "k", now.Add(2*time.Minute)); !errors.Is(err, identity.ErrNoPending) {
		t.Fatalf("an expired step is %v", err)
	}
	if err := s.Delete(ctx, "oidc", "k"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(ctx, "oidc", "k", now); !errors.Is(err, identity.ErrNoPending) {
		t.Fatalf("a deleted step is %v", err)
	}
}

func testPendingExpiry(t *testing.T, b PendingBackend) {
	ctx := context.Background()
	s, _ := b.New(t)
	now := time.Now()
	putPending(t, s, identity.Pending{Kind: "magic", Key: "gone", Value: []byte("x"), Expires: now.Add(-time.Second)})
	if _, err := s.Get(ctx, "magic", "gone", now); !errors.Is(err, identity.ErrNoPending) {
		t.Fatalf("an expired step is %v", err)
	}
	if _, err := s.Take(ctx, "magic", "gone", now); !errors.Is(err, identity.ErrNoPending) {
		t.Fatalf("taking an expired step is %v", err)
	}
	putPending(t, s, identity.Pending{Kind: "magic", Key: "old", Value: []byte("x"), Expires: now.Add(-time.Second)})
	putPending(t, s, identity.Pending{Kind: "magic", Key: "live", Value: []byte("x"), Expires: now.Add(time.Minute)})
	if _, err := s.Fail(ctx, "magic", "old"); !errors.Is(err, identity.ErrNoPending) {
		t.Fatalf("the expired step outlived the next Put: %v", err)
	}
}

func testPendingPerIP(t *testing.T, b PendingBackend) {
	ctx := context.Background()
	s, _ := b.New(t)
	now := time.Now()
	for i := range identity.PendingPerIP + 5 {
		putPending(t, s, identity.Pending{Kind: "passkey", Key: strconv.Itoa(i), IP: "192.0.2.1", Value: []byte("x"), Expires: now.Add(time.Minute + time.Duration(i)*time.Second)})
	}
	putPending(t, s, identity.Pending{Kind: "passkey", Key: "other", IP: "192.0.2.2", Value: []byte("x"), Expires: now.Add(time.Second)})
	held := 0
	for i := range identity.PendingPerIP + 5 {
		_, err := s.Get(ctx, "passkey", strconv.Itoa(i), now)
		switch {
		case err == nil:
			held++
		case i >= 5:
			t.Fatalf("step %d of the address was dropped before an older one: %v", i, err)
		}
	}
	if held != identity.PendingPerIP {
		t.Fatalf("one address holds %d steps", held)
	}
	if _, err := s.Get(ctx, "passkey", "other", now); err != nil {
		t.Fatalf("another address lost its step: %v", err)
	}
}

func fill(t *testing.T, b PendingBackend, s identity.PendingStore, kind string, n int, expires time.Time) {
	if b.Bulk != nil {
		b.Bulk(t, kind, n, expires)
		return
	}
	for i := range n {
		putPending(t, s, identity.Pending{Kind: kind, Key: "bulk" + strconv.Itoa(i), Value: []byte("x"), Expires: expires.Add(time.Duration(i) * time.Millisecond)})
	}
}

func testPendingLimit(t *testing.T, b PendingBackend) {
	ctx := context.Background()
	s, _ := b.New(t)
	now := time.Now()
	putPending(t, s, identity.Pending{Kind: "local", Key: "first", Value: []byte("x"), Expires: now.Add(30 * time.Minute)})
	fill(t, b, s, "local", identity.PendingLimit-1, now.Add(time.Hour))
	err := s.Put(ctx, identity.Pending{Kind: "local", Key: "refused", Value: []byte("x"), Expires: now.Add(time.Hour)})
	if !errors.Is(err, identity.ErrPendingFull) {
		t.Fatalf("a full kind took a step without Evict: %v", err)
	}
	putPending(t, s, identity.Pending{Kind: "local", Key: "evicting", IP: "192.0.2.9", Value: []byte("x"), Expires: now.Add(time.Hour), Evict: true})
	if _, err := s.Get(ctx, "local", "first", now); !errors.Is(err, identity.ErrNoPending) {
		t.Fatalf("the oldest step survived an evicting Put: %v", err)
	}
	if _, err := s.Get(ctx, "local", "evicting", now); err != nil {
		t.Fatal(err)
	}
	putPending(t, s, identity.Pending{Kind: "oidc", Key: "elsewhere", Value: []byte("x"), Expires: now.Add(time.Hour)})
}

func testPendingTakeOnce(t *testing.T, b PendingBackend) {
	ctx := context.Background()
	s, again := b.New(t)
	other := again()
	now := time.Now()
	for i := range 20 {
		key := strconv.Itoa(i)
		putPending(t, s, identity.Pending{Kind: "oidc", Key: key, Value: []byte("v" + key), Expires: now.Add(time.Minute)})
		var wg sync.WaitGroup
		got := make([]error, 2)
		for j, st := range []identity.PendingStore{s, other} {
			wg.Go(func() {
				p, err := st.Take(ctx, "oidc", key, now)
				if err == nil && string(p.Value) != "v"+key {
					err = errors.New("took the wrong value " + string(p.Value))
				}
				got[j] = err
			})
		}
		wg.Wait()
		won := 0
		for _, err := range got {
			switch {
			case err == nil:
				won++
			case !errors.Is(err, identity.ErrNoPending):
				t.Fatal(err)
			}
		}
		if won != 1 {
			t.Fatalf("step %s was taken %d times", key, won)
		}
	}
}

func testPendingFail(t *testing.T, b PendingBackend) {
	ctx := context.Background()
	s, again := b.New(t)
	other := again()
	now := time.Now()
	putPending(t, s, identity.Pending{Kind: "magic", Key: "k", Value: []byte("x"), Expires: now.Add(time.Minute)})
	const n = 20
	seen := make([]int, n)
	var wg sync.WaitGroup
	for i := range n {
		st := s
		if i%2 == 1 {
			st = other
		}
		wg.Go(func() {
			got, err := st.Fail(ctx, "magic", "k")
			if err != nil {
				t.Error(err)
			}
			seen[i] = got
		})
	}
	wg.Wait()
	slices.Sort(seen)
	for i, v := range seen {
		if v != i+1 {
			t.Fatalf("concurrent failures counted %v", seen)
		}
	}
	p, err := s.Get(ctx, "magic", "k", now)
	if err != nil || p.Attempts != n {
		t.Fatalf("got %+v, %v", p, err)
	}
	if _, err := s.Fail(ctx, "magic", "missing"); !errors.Is(err, identity.ErrNoPending) {
		t.Fatalf("failing a missing step is %v", err)
	}
}

func testPendingReplace(t *testing.T, b PendingBackend) {
	ctx := context.Background()
	s, _ := b.New(t)
	now := time.Now()
	for i := range identity.PendingPerIP {
		putPending(t, s, identity.Pending{Kind: "passkey", Key: strconv.Itoa(i), IP: "192.0.2.1", Value: []byte("x"), Expires: now.Add(time.Minute + time.Duration(i)*time.Second)})
	}
	putPending(t, s, identity.Pending{Kind: "passkey", Key: "3", IP: "192.0.2.1", Value: []byte("y"), Expires: now.Add(time.Hour)})
	for i := range identity.PendingPerIP {
		if _, err := s.Get(ctx, "passkey", strconv.Itoa(i), now); err != nil {
			t.Fatalf("replacing a step dropped step %d: %v", i, err)
		}
	}
	if p, _ := s.Get(ctx, "passkey", "3", now); string(p.Value) != "y" {
		t.Fatalf("the step was not replaced: %q", p.Value)
	}
}
