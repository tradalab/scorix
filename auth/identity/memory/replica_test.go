package memory_test

import (
	"testing"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/identitytest"
	"github.com/tradalab/scorix/auth/identity/memory"
)

func TestMemoryOutbox(t *testing.T) {
	identitytest.RunOutbox(t, identitytest.OutboxBackend{New: func(*testing.T) (identity.Outbox, func() identity.Outbox) {
		o := &memory.Outbox{}
		return o, func() identity.Outbox { return o }
	}})
}

func TestMemoryBus(t *testing.T) {
	identitytest.RunBus(t, identitytest.BusBackend{New: func(*testing.T) (identity.Bus, func() identity.Bus) {
		b := memory.NewBus()
		return b, func() identity.Bus { return b }
	}})
}
