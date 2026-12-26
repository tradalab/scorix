package kernel

import (
	"context"
	"errors"
	"testing"

	"github.com/tradalab/scorix/fault"
)

func TestACapCountsRunningCallsAndARefusalHoldsNothing(t *testing.T) {
	g := &memoryInFlight{running: map[string]int{}}
	r := Rule{Caps: []Cap{{Calls: 2, Per: PerAll}, {Calls: 1, Per: PerCaller}}}
	hold := func(who string) (func(), error) { return r.Hold(t.Context(), g, "/s/Do", user(who)) }
	ana, err := hold("ana")
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, err := hold("ana"); fault.CodeOf(err) != fault.CodeOverloaded {
			t.Fatalf("ana's second call = %v", err)
		}
	}
	bo, err := hold("bo")
	if err != nil {
		t.Fatalf("ana's refused calls still take places: %v", err)
	}
	if _, err := hold("cy"); fault.CodeOf(err) != fault.CodeOverloaded {
		t.Fatalf("a third caller = %v, want the cap on all to hold", err)
	}
	ana()
	bo()
	if len(g.running) != 0 {
		t.Fatalf("still counted after every call ended: %v", g.running)
	}
	if again, err := hold("ana"); err != nil {
		t.Fatalf("a place that was given back is still taken: %v", err)
	} else {
		again()
	}
}

type acquireFunc func(context.Context, string, int) (func(), bool, error)

func (f acquireFunc) Acquire(ctx context.Context, key string, limit int) (func(), bool, error) {
	return f(ctx, key, limit)
}

func TestACapWhoseStoreFailsRefusesTheCallUnlessItFallsBackToThisProcess(t *testing.T) {
	gone := errors.New("no store")
	down := acquireFunc(func(context.Context, string, int) (func(), bool, error) { return nil, false, gone })
	r := Rule{Caps: []Cap{{Calls: 1, Per: PerAll}}}
	if _, err := r.Hold(t.Context(), down, "/s/Do", user("ana")); fault.CodeOf(err) != fault.CodeUnavailable {
		t.Fatalf("with no store = %v", err)
	}
	heard := 0
	g := FallbackInFlight(down, func(error) { heard++ })
	release, err := r.Hold(t.Context(), g, "/s/Do", user("ana"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Hold(t.Context(), g, "/s/Do", user("bo")); fault.CodeOf(err) != fault.CodeOverloaded {
		t.Fatalf("the second call = %v, want this process to hold the cap", err)
	}
	release()
	if _, err := r.Hold(t.Context(), g, "/s/Do", user("bo")); err != nil || heard != 3 {
		t.Fatalf("after release = %v, heard %d errors", err, heard)
	}
}

func TestAStoreFailingOnTheSecondCapGivesTheFirstPlaceBack(t *testing.T) {
	g := &memoryInFlight{running: map[string]int{}}
	calls := 0
	half := acquireFunc(func(ctx context.Context, key string, limit int) (func(), bool, error) {
		if calls++; calls == 2 {
			return nil, false, errors.New("gone")
		}
		return g.Acquire(ctx, key, limit)
	})
	r := Rule{Caps: []Cap{{Calls: 5, Per: PerAll}, {Calls: 5, Per: PerCaller}}}
	if _, err := r.Hold(t.Context(), half, "/s/Do", user("ana")); err == nil || len(g.running) != 0 {
		t.Fatalf("err %v, still held %v", err, g.running)
	}
}
