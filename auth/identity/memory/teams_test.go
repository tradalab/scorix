package memory_test

import (
	"testing"

	"github.com/tradalab/scorix/auth/identity/identitytest"
	"github.com/tradalab/scorix/auth/identity/memory"
)

func TestMemoryTeams(t *testing.T) {
	identitytest.RunTeams(t, identitytest.TeamsBackend{New: func(*testing.T) identitytest.Teams { return memory.NewTeams() }})
}
