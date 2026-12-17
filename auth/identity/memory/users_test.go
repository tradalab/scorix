package memory_test

import (
	"testing"

	"github.com/tradalab/scorix/auth/identity/identitytest"
	"github.com/tradalab/scorix/auth/identity/memory"
)

func TestMemoryUsers(t *testing.T) {
	identitytest.RunUsers(t, identitytest.UsersBackend{New: func(*testing.T) identitytest.Users { return memory.NewUsers() }})
}
