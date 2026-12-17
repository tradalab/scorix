package web

import (
	"context"
	"testing"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/kernel"
)

func TestTheSweepExpiresAServiceAccountWhoseOwnerIsGone(t *testing.T) {
	ctx := context.Background()
	s := localSite(t, Options{})
	acc := s.srv.Accounts()
	ana := s.user(t, identity.User{Login: "ana"}, goodPassword)
	bo := s.user(t, identity.User{Login: "bo"}, goodPassword)
	made := func(owner identity.User, login string) identity.User {
		as := kernel.WithPrincipal(ctx, kernel.Principal{Kind: kernel.User, ID: owner.ID})
		u, err := acc.Create(as, identity.User{Login: login, Kind: identity.Service}, "", nil)
		if err != nil || u.Owner != owner.ID {
			t.Fatalf("a service account made by %s: owner %q, %v", owner.Login, u.Owner, err)
		}
		return u
	}
	orphan, kept := made(ana, "ana-bot"), made(bo, "bo-bot")
	if err := acc.Delete(ctx, ana.ID); err != nil {
		t.Fatal(err)
	}
	if n, err := acc.DisableInactive(ctx, 0); err != nil || n != 1 {
		t.Fatalf("DisableInactive = %d, %v, want the one orphan", n, err)
	}
	if got, _ := s.dir.Get(ctx, orphan.ID); !got.Disabled || got.ExpiresAt == nil {
		t.Errorf("the orphaned service account: disabled %v, expires %v", got.Disabled, got.ExpiresAt)
	}
	if got, _ := s.dir.Get(ctx, kept.ID); got.Disabled {
		t.Error("a service account whose owner is still here was disabled")
	}
}
