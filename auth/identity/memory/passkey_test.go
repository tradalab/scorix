package memory_test

import (
	"testing"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/identitytest"
	"github.com/tradalab/scorix/auth/identity/memory"
)

func TestMemoryPasskeys(t *testing.T) {
	identitytest.RunPasskeys(t, identitytest.PasskeysBackend{New: func(*testing.T) identity.PasskeyStore { return memory.NewPasskeys() }})
}
