package memory_test

import (
	"testing"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/identitytest"
	"github.com/tradalab/scorix/auth/identity/memory"
)

func TestMemoryPending(t *testing.T) {
	identitytest.RunPending(t, identitytest.PendingBackend{New: func(*testing.T) (identity.PendingStore, func() identity.PendingStore) {
		s := memory.NewPending()
		return s, func() identity.PendingStore { return s }
	}})
}
