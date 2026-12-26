package kernel

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/tradalab/scorix/fault"
)

func clocked() (*memoryLimiter, *time.Time) {
	now := time.Unix(1_000_000, 0)
	m := NewMemoryLimiter().(*memoryLimiter)
	m.now = func() time.Time { return now }
	return m, &now
}

func TestARateLetsItsCallsThroughAtOnceThenOneAtATime(t *testing.T) {
	m, now := clocked()
	take := func() time.Duration {
		wait, err := m.Take(t.Context(), "k", 3, 30*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		return wait
	}
	for i := range 3 {
		if w := take(); w != 0 {
			t.Fatalf("call %d waits %v, want the burst to pass", i, w)
		}
	}
	if w := take(); w != 10*time.Second {
		t.Fatalf("the fourth waits %v, want 10s", w)
	}
	*now = now.Add(10 * time.Second)
	if w := take(); w != 0 {
		t.Fatalf("after the wait it named, a call still waits %v", w)
	}
	if w := take(); w != 10*time.Second {
		t.Fatalf("the next waits %v; a refused call must not have been counted", w)
	}
	if w, _ := m.Take(t.Context(), "other", 3, 30*time.Second); w != 0 {
		t.Fatalf("another key waits %v", w)
	}
}

func TestAMemoryLimiterForgetsKeysThatAreFreeAgain(t *testing.T) {
	m, now := clocked()
	for _, k := range []string{"a", "b"} {
		_, _ = m.Take(t.Context(), k, 1, time.Second)
	}
	*now = now.Add(2 * time.Minute)
	_, _ = m.Take(t.Context(), "c", 1, time.Second)
	if len(m.next) != 1 {
		t.Fatalf("%d keys kept, want only the live one", len(m.next))
	}
}

func user(id string) Principal { return Principal{Kind: User, ID: id} }

func TestWhoSharesACount(t *testing.T) {
	agent := Principal{Kind: Agent, ID: "mcp:claude"}
	bg := context.Background()
	for name, c := range map[string]struct {
		per          RatePer
		first, other context.Context
		p, q         Principal
		shared       bool
	}{
		"two people":                          {PerCaller, bg, bg, user("a"), user("b"), false},
		"one person":                          {PerCaller, bg, bg, user("a"), user("a"), true},
		"one agent for two people":            {PerCaller, WithAct(bg, []Principal{user("a"), agent}), WithAct(bg, []Principal{user("b"), agent}), agent, agent, false},
		"anonymous at two addresses":          {PerCaller, WithAddress(bg, "1.1.1.1"), WithAddress(bg, "2.2.2.2"), Principal{Kind: Anonymous}, Principal{Kind: Anonymous}, false},
		"two people of one tenant":            {PerTenant, WithTenant(bg, "org"), WithTenant(bg, "org"), user("a"), user("b"), true},
		"one person in two tenants":           {PerTenant, WithTenant(bg, "x"), WithTenant(bg, "y"), user("a"), user("a"), false},
		"two people with no tenant":           {PerTenant, bg, bg, user("a"), user("b"), false},
		"everyone":                            {PerAll, bg, bg, user("a"), user("b"), true},
		"two people at one address":           {PerAddress, WithAddress(bg, "1.1.1.1"), WithAddress(bg, "1.1.1.1"), user("a"), user("b"), true},
		"two people with no address":          {PerAddress, bg, bg, user("a"), user("b"), false},
		"names that would join into the same": {PerCaller, bg, WithAct(bg, []Principal{user("a")}), user(`a" user:"b`), user("b"), false},
	} {
		r := Rule{Rates: []Rate{{Calls: 1, Window: time.Minute, Per: c.per}}}
		lim, _ := clocked()
		call := func(ctx context.Context, p Principal) error {
			if err := r.ThrottleAddress(ctx, lim, "/x"); err != nil {
				return err
			}
			return r.ThrottleCaller(ctx, lim, "/x", p)
		}
		if err := call(c.first, c.p); err != nil {
			t.Fatalf("%s: the first call = %v", name, err)
		}
		err := call(c.other, c.q)
		if (err != nil) != c.shared {
			t.Errorf("%s: the second call = %v, want a shared count %v", name, err, c.shared)
		}
		if err == nil {
			continue
		}
		if after, ok := RetryAfter(err); fault.CodeOf(err) != fault.CodeOverloaded || !ok || after != 60 {
			t.Errorf("%s: refused with %v after %d, want overloaded naming 60s", name, err, after)
		}
		if err := r.ThrottleCaller(c.other, lim, "/y", c.q); err != nil {
			t.Errorf("%s: another procedure shares the count: %v", name, err)
		}
	}
}

type brokenLimiter struct{}

func (brokenLimiter) Take(context.Context, string, int, time.Duration) (time.Duration, error) {
	return 0, errors.New("down")
}

func TestABrokenLimiterRefusesUnlessItHasAFallback(t *testing.T) {
	r := Rule{Rates: []Rate{{Calls: 1, Window: time.Minute, Per: PerCaller}}}
	if err := r.ThrottleCaller(t.Context(), brokenLimiter{}, "/x", user("a")); fault.CodeOf(err) != fault.CodeUnavailable {
		t.Errorf("without a fallback = %v, want unavailable", err)
	}
	heard := 0
	lim := FallbackLimiter(brokenLimiter{}, func(error) { heard++ })
	first, second := r.ThrottleCaller(t.Context(), lim, "/x", user("a")), r.ThrottleCaller(t.Context(), lim, "/x", user("a"))
	if first != nil || fault.CodeOf(second) != fault.CodeOverloaded || heard != 2 {
		t.Errorf("with a fallback: %v then %v, heard %d", first, second, heard)
	}
}
