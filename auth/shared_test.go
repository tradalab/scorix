package auth

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/backend"
	"github.com/tradalab/scorix/auth/identity/memory"
)

func TestASharedStoreWithoutCrossProcessLocksAndBusRefusesToServe(t *testing.T) {
	alone := backend.Backend{Accounts: memory.NewUsers()}
	if err := sharedReady(alone); err != nil {
		t.Fatalf("a store one process serves: %v", err)
	}
	shared := alone
	shared.Shared = true
	err := sharedReady(shared)
	for _, part := range []string{"Stores.Serial", "Stores.Pending", "Jobs", "Bus", "holds throttles"} {
		if err == nil || !strings.Contains(err.Error(), part) {
			t.Errorf("a shared store without %s: %v", part, err)
		}
	}
	whole := backend.Backend{Shared: true, Accounts: holdingUsers{memory.NewUsers()}, Jobs: everyJob{}, Bus: noBus{},
		Stores: identity.Stores{Serial: &identity.ProcessSerializer{}, Pending: memory.NewPending()}}
	if err := sharedReady(whole); err != nil {
		t.Fatalf("a shared store with every part: %v", err)
	}
}

type holdingUsers struct{ *memory.Users }

func (holdingUsers) HoldThrottle(context.Context, string) (func(), error) { return func() {}, nil }

type everyJob struct{}

func (everyJob) ClaimJob(context.Context, string, time.Time, time.Duration) (bool, error) {
	return true, nil
}

type noBus struct{}

func (noBus) OpenBus(context.Context) (identity.Bus, func(), error) { return nil, func() {}, nil }
