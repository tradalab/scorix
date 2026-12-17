package app

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
)

func TestTheStepUpWindowIsTheOneOptionsLifetimesSets(t *testing.T) {
	p := &presence{}
	a, _ := ruledApp(t, Options{Verify: p.verify, Lifetimes: Lifetimes{StepUp: time.Minute}})
	now := time.Unix(1_000_000, 0)
	a.lock.now = func() time.Time { return now }
	a.Rule("keys:flush", kernel.Rule{Effect: kernel.EffectDestructive, Acr: AcrLocalBio})
	step, _ := json.Marshal(map[string]string{"acr": AcrLocalBio, "procedure": "keys:flush"})
	if _, err := a.reg.Invoke(fromWindow(), "sys:auth:stepUp", step); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	if _, err := a.reg.Invoke(fromWindow(), "keys:flush", nil); fault.CodeOf(err) != fault.CodeStepUp {
		t.Fatalf("a one-minute step-up still held after a minute: %v", err)
	}
}

type countingPolicy struct{ asked atomic.Int32 }

func (c *countingPolicy) Allow(context.Context, kernel.Principal, string) error {
	c.asked.Add(1)
	return nil
}

func TestASocketReusesAnEventDecisionForTheLifetimeOptionsSets(t *testing.T) {
	for name, c := range map[string]struct {
		life time.Duration
		want int32
	}{"by default": {0, 1}, "a nanosecond": {time.Nanosecond, 2}} {
		t.Run(name, func(t *testing.T) {
			pol := &countingPolicy{}
			a, err := New(Options{URL: "scorix://app/index.html", Policy: pol, Lifetimes: Lifetimes{EventDecision: c.life}})
			if err != nil {
				t.Fatal(err)
			}
			a.EventRule("conn:changed", kernel.Rule{Permission: "conn.read"})
			bo := listen(a, remote("bo"))
			for range 2 {
				a.Emit("conn:changed", nil)
				time.Sleep(time.Millisecond)
				a.Emit("tick", nil)
				heardBefore(t, bo, "tick")
			}
			if got := pol.asked.Load(); got != c.want {
				t.Fatalf("the policy was asked %d times, want %d", got, c.want)
			}
		})
	}
}

type countingEngine struct{ asked atomic.Int32 }

func (c *countingEngine) Check(context.Context, authz.Request) (authz.Decision, error) {
	c.asked.Add(1)
	return authz.Decision{Allow: true}, nil
}

func TestTheAuthorizerCachesDecisionsForTheLifetimeOptionsSets(t *testing.T) {
	for name, c := range map[string]struct {
		life time.Duration
		want int32
	}{"by default": {0, 1}, "off": {-1, 2}} {
		t.Run(name, func(t *testing.T) {
			e := &countingEngine{}
			a, err := New(Options{URL: "scorix://app/index.html", Authz: Authz{Engine: e}, Lifetimes: Lifetimes{AuthzCache: c.life}})
			if err != nil {
				t.Fatal(err)
			}
			if err := a.startAuthz(context.Background(), false); err != nil {
				t.Fatal(err)
			}
			bo := kernel.Principal{Kind: kernel.User, ID: "bo"}
			for range 2 {
				if err := a.Authz().Allow(context.Background(), bo, PermAuditRead); err != nil {
					t.Fatal(err)
				}
			}
			if got := e.asked.Load(); got != c.want {
				t.Fatalf("the engine was asked %d times, want %d", got, c.want)
			}
		})
	}
}
