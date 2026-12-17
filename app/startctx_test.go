package app

import (
	"context"
	"errors"
	"testing"
)

type ctxAuth struct {
	fakeAuth
	got context.Context
}

func (c *ctxAuth) Open(ctx context.Context, _ bool) (AuthzParts, error) {
	c.got = ctx
	return AuthzParts{}, ctx.Err()
}

func TestAStopSignalDuringStartupCancelsOpeningTheAuth(t *testing.T) {
	t.Setenv("SCORIX_AUTHZ_MODE", "")
	f := &ctxAuth{}
	a, err := New(Options{URL: "scorix://app/index.html", Auth: f})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.stopModules)
	if err := a.startModules(); err != nil {
		t.Fatal(err)
	}
	stopped, stop := context.WithCancel(context.Background())
	stop()
	if err := a.startAuthz(stopped, true); !errors.Is(err, context.Canceled) {
		t.Fatalf("opening under a stopped context gave %v", err)
	}
	if f.got != stopped {
		t.Fatal("Auth.Open did not get the startup context, so a migration it runs could not be stopped")
	}
}
