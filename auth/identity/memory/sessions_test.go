package memory_test

import (
	"fmt"
	"testing"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/identitytest"
	"github.com/tradalab/scorix/auth/identity/memory"
)

func TestMemorySessions(t *testing.T) {
	identitytest.Run(t, identitytest.Backend{
		New: func(*testing.T) func() identity.SessionStore {
			s := memory.NewSessions()
			return func() identity.SessionStore { return s }
		},
		Dump: func(_ *testing.T, s identity.SessionStore) string { return fmt.Sprintf("%+v", s) },
	})
}
