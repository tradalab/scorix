package identity_test

import (
	"context"
	"testing"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/memory"
	"github.com/tradalab/scorix/kernel"
)

func TestAStoreWithoutSIDlessDeleteEndsEverySessionOfTheSubject(t *testing.T) {
	ctx := context.Background()
	s := identity.NewSessions(struct{ identity.SessionStore }{memory.NewSessions()})
	ana := kernel.Principal{Kind: kernel.User, ID: "ana"}
	for _, sid := range []string{"", "https://op s1"} {
		if _, err := s.Start(ctx, identity.Session{Principal: ana, Subject: "https://op ana", SID: sid}); err != nil {
			t.Fatal(err)
		}
	}
	n, err := s.EndOIDCSubjectWithoutSID(ctx, "https://op ana")
	if err != nil || n != 2 {
		t.Fatalf("ended %d sessions, %v; a store that cannot tell sid-less sessions apart must end both", n, err)
	}
}
