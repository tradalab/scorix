package authz_test

import (
	"context"
	"sync"
	"testing"

	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/observe"
)

type countingMetrics struct {
	mu  sync.Mutex
	got map[string]int64
}

func (m *countingMetrics) key(name string, labels []observe.Label) string {
	k := name
	for _, l := range labels {
		k += " " + l.Key + "=" + l.Value
	}
	return k
}

func (m *countingMetrics) Add(_ context.Context, name string, delta int64, labels ...observe.Label) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.got[m.key(name, labels)] += delta
}

func (m *countingMetrics) Set(_ context.Context, name string, value int64, labels ...observe.Label) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.got[m.key(name, labels)] = value
}

type byAction map[string]bool

func (b byAction) Check(_ context.Context, r authz.Request) (authz.Decision, error) {
	return authz.Decision{Allow: b[r.Action]}, nil
}

func TestEveryDecisionIsCountedByOutcomeAndPermission(t *testing.T) {
	m := &countingMetrics{got: map[string]int64{}}
	ctx := observe.WithMetrics(context.Background(), m)
	a := authz.New(byAction{"doc.read": true}, authz.Options{})
	t.Cleanup(a.Close)
	ana := authz.Entity{Type: "user", ID: "ana"}
	for _, action := range []string{"doc.read", "doc.read", "doc.delete"} {
		if _, err := a.Check(ctx, authz.Request{Subject: ana, Action: action}); err != nil {
			t.Fatal(err)
		}
	}
	if got := m.got["scorix.authz.decisions decision=allow permission=doc.read"]; got != 2 {
		t.Errorf("allowed doc.read counted %d, want 2 (a cached decision is still a decision): %v", got, m.got)
	}
	if got := m.got["scorix.authz.decisions decision=deny permission=doc.delete"]; got != 1 {
		t.Errorf("denied doc.delete counted %d, want 1: %v", got, m.got)
	}
}
