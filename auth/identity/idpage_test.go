package identity_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/memory"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/pat"
)

func TestAnIdPUsersSessionsAndTokensStopAfterTheMaxAgeUntilTheySignInAgain(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	users := memory.NewUsers()
	idp := identity.User{ID: "u-idp", Login: "ana", Kind: identity.Person, Source: "oidc:https://idp.example", Stamp: "s", Created: now}
	local := identity.User{ID: "u-local", Login: "bo", Kind: identity.Person, Source: "local", Stamp: "s", Created: now}
	for _, u := range []identity.User{idp, local} {
		if err := users.Create(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	if err := users.SetLastSignIn(ctx, idp.ID, now); err != nil {
		t.Fatal(err)
	}
	maxAge := 7 * 24 * time.Hour
	stamps := &identity.UserStamps{Users: users, Now: clock, IdPMaxAge: maxAge}
	pats := &identity.PATs{Tokens: memory.NewTokens(), Users: users, Now: clock, IdPMaxAge: maxAge}
	text, tok, err := pats.Issue(ctx, "scx", idp.ID, "ci", []string{"*"}, time.Time{})
	if err != nil || text == "" {
		t.Fatal(err)
	}
	p := kernel.Principal{Kind: kernel.User, ID: idp.ID}
	if _, err := stamps.Stamp(ctx, p); err != nil {
		t.Fatalf("a fresh IdP user: %v", err)
	}
	now = now.Add(maxAge + time.Hour)
	stamps.Forget(idp.ID)
	if _, err := stamps.Stamp(ctx, p); !errors.Is(err, identity.ErrUserGone) {
		t.Fatalf("a stale IdP user's session = %v, want ErrUserGone", err)
	}
	if _, err := pats.Lookup(ctx, tok.Hash); !errors.Is(err, pat.ErrUnknown) {
		t.Fatalf("a stale IdP user's token = %v, want ErrUnknown", err)
	}
	if _, err := stamps.Stamp(ctx, kernel.Principal{Kind: kernel.User, ID: local.ID}); err != nil {
		t.Fatalf("a local user is not bound by the IdP max age: %v", err)
	}
	if err := users.SetLastSignIn(ctx, idp.ID, now); err != nil {
		t.Fatal(err)
	}
	stamps.Forget(idp.ID)
	if _, err := stamps.Stamp(ctx, p); err != nil {
		t.Fatalf("after a fresh sign-in: %v", err)
	}
	if _, err := pats.Lookup(ctx, tok.Hash); err != nil {
		t.Fatalf("the token after a fresh sign-in: %v", err)
	}
	stamps.IdPMaxAge, pats.IdPMaxAge = 0, 0
	now = now.Add(365 * 24 * time.Hour)
	stamps.Forget(idp.ID)
	if _, err := stamps.Stamp(ctx, p); err != nil {
		t.Fatalf("with the max age off: %v", err)
	}
}
