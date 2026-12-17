package identity_test

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/identitytest"
	"github.com/tradalab/scorix/auth/identity/memory"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/pat"
)

func TestMemoryTokens(t *testing.T) {
	identitytest.RunTokens(t, identitytest.TokensBackend{New: func(*testing.T) identity.TokenStore { return memory.NewTokens() }})
}

type patFixture struct {
	users *memory.Users
	pats  *identity.PATs
	held  map[string][]string
}

func newPATs(t *testing.T) *patFixture {
	t.Helper()
	f := &patFixture{users: memory.NewUsers(), held: map[string][]string{}}
	f.pats = &identity.PATs{
		Tokens: memory.NewTokens(),
		Users:  f.users,
		Permissions: func(_ context.Context, owner identity.User) ([]string, error) {
			return f.held[owner.ID], nil
		},
		Now: func() time.Time { return start },
	}
	if err := f.users.Create(context.Background(), identity.User{ID: "ana", Login: "ana", Kind: identity.Person, Stamp: "s1"}); err != nil {
		t.Fatal(err)
	}
	return f
}

func authenticate(a pat.Authenticator, token string) (context.Context, error) {
	h := http.Header{}
	h.Set("Authorization", "Bearer "+token)
	return a.Authenticate(context.Background(), kernel.Call{Header: h})
}

func TestATokensScopesAreItsAbilitiesCutToWhatTheOwnerHoldsNow(t *testing.T) {
	ctx := context.Background()
	f := newPATs(t)
	f.held["ana"] = []string{"orders.read", "orders.write", "users.read"}
	text, _, err := f.pats.Issue(ctx, "app", "ana", "ci", []string{"orders.read", "orders.write", "billing.read"}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	a := pat.Authenticator{Prefix: "app", Store: f.pats}
	got, err := authenticate(a, text)
	if err != nil {
		t.Fatal(err)
	}
	scopes, _ := pat.ScopesFrom(got)
	if want := []string{"orders.read", "orders.write"}; !slices.Equal(scopes, want) {
		t.Fatalf("scopes = %v, want %v", scopes, want)
	}
	if p, _ := kernel.PrincipalFrom(got); p != (kernel.Principal{Kind: kernel.User, ID: "ana"}) {
		t.Fatalf("principal = %+v", p)
	}
	f.held["ana"] = []string{"orders.read"}
	got, err = authenticate(a, text)
	if err != nil {
		t.Fatal(err)
	}
	if scopes, _ := pat.ScopesFrom(got); !slices.Equal(scopes, []string{"orders.read"}) {
		t.Fatalf("scopes after the owner lost orders.write = %v", scopes)
	}
}

func TestIntersectTreatsAStarAsEverythingTheOtherSideHas(t *testing.T) {
	for _, c := range []struct{ abilities, held, want []string }{
		{[]string{"*"}, []string{"b", "a"}, []string{"a", "b"}},
		{[]string{"b", "a", "a"}, []string{"*"}, []string{"a", "b"}},
		{[]string{"a"}, nil, []string{}},
		{[]string{"a", "c"}, []string{"c", "d"}, []string{"c"}},
	} {
		if got := identity.Intersect(c.abilities, c.held); !slices.Equal(got, c.want) || got == nil {
			t.Errorf("Intersect(%v, %v) = %v, want %v", c.abilities, c.held, got, c.want)
		}
	}
}

func TestAStampChangeKeepsTokensButDisablingOrDeletingTheOwnerEndsThem(t *testing.T) {
	ctx := context.Background()
	f := newPATs(t)
	f.held["ana"] = []string{"*"}
	text, _, err := f.pats.Issue(ctx, "app", "ana", "ci", []string{"orders.read"}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	a := pat.Authenticator{Prefix: "app", Store: f.pats}
	u, _ := f.users.Get(ctx, "ana")
	u.Stamp = identity.NewStamp()
	if err := f.users.Update(ctx, u); err != nil {
		t.Fatal(err)
	}
	if _, err := authenticate(a, text); err != nil {
		t.Fatalf("after a stamp change = %v, want the token to work", err)
	}
	u.Disabled = true
	if err := f.users.Update(ctx, u); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pats.Lookup(ctx, pat.Hash(text)); !errors.Is(err, pat.ErrUnknown) {
		t.Fatalf("Lookup with a disabled owner = %v, want pat.ErrUnknown", err)
	}
	if _, err := authenticate(a, text); err == nil {
		t.Fatal("a disabled owner's token was accepted")
	}
	u.Disabled = false
	if err := f.users.Update(ctx, u); err != nil {
		t.Fatal(err)
	}
	if err := f.users.Delete(ctx, "ana"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pats.Lookup(ctx, pat.Hash(text)); !errors.Is(err, pat.ErrUnknown) {
		t.Fatalf("Lookup with a deleted owner = %v, want pat.ErrUnknown", err)
	}
}

func TestARevokedTokenIsRefusedAndItsUseIsRecorded(t *testing.T) {
	ctx := context.Background()
	f := newPATs(t)
	f.pats.Permissions = nil
	text, tok, err := f.pats.Issue(ctx, "app", "ana", "ci", []string{"orders.read"}, start.Add(100*365*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	g, err := f.pats.Lookup(ctx, tok.Hash)
	if err != nil || !g.Expires.Equal(start.Add(100*365*24*time.Hour)) || !slices.Equal(g.Scopes, []string{"orders.read"}) {
		t.Fatalf("Lookup = %+v %v", g, err)
	}
	if _, err := authenticate(pat.Authenticator{Prefix: "app", Store: f.pats}, text); err != nil {
		t.Fatal(err)
	}
	stored, err := f.pats.Tokens.Token(ctx, tok.Hash)
	if err != nil || stored.LastUsed.IsZero() {
		t.Fatalf("LastUsed after a call = %v %v, want it set", stored.LastUsed, err)
	}
	if err := f.pats.Tokens.DeleteToken(ctx, tok.Hash); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pats.Lookup(ctx, tok.Hash); !errors.Is(err, pat.ErrUnknown) {
		t.Fatalf("a revoked token = %v, want pat.ErrUnknown", err)
	}
}

func TestIssueRefusesAnUnknownOrDisabledOwner(t *testing.T) {
	ctx := context.Background()
	f := newPATs(t)
	if _, _, err := f.pats.Issue(ctx, "app", "nobody", "x", nil, time.Time{}); !errors.Is(err, identity.ErrNoUser) {
		t.Fatalf("Issue for nobody = %v, want ErrNoUser", err)
	}
	u, _ := f.users.Get(ctx, "ana")
	u.Disabled = true
	_ = f.users.Update(ctx, u)
	if _, _, err := f.pats.Issue(ctx, "app", "ana", "x", nil, time.Time{}); !errors.Is(err, identity.ErrNoUser) {
		t.Fatalf("Issue for a disabled owner = %v, want ErrNoUser", err)
	}
}

func TestAServiceAccountHasNoPasswordAndActsAsAServicePrincipal(t *testing.T) {
	ctx := context.Background()
	f := newPATs(t)
	f.pats.Permissions = nil
	svc, err := identity.NewServiceAccount(ctx, f.users, "deploy-bot", "Deploy bot", start)
	if err != nil {
		t.Fatal(err)
	}
	if svc.Kind != identity.Service {
		t.Fatalf("Kind = %s", svc.Kind)
	}
	if _, err := f.users.Password(ctx, svc.ID); !errors.Is(err, identity.ErrNoPassword) {
		t.Fatalf("Password = %v, want ErrNoPassword", err)
	}
	if _, err := identity.Authenticate(ctx, f.users, f.users, "deploy-bot", ""); !errors.Is(err, identity.ErrSignInFailed) {
		t.Fatalf("a password sign-in = %v, want ErrSignInFailed", err)
	}
	_, tok, err := f.pats.Issue(ctx, "app", svc.ID, "deploy", []string{"*"}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	g, err := f.pats.Lookup(ctx, tok.Hash)
	if err != nil || g.Principal != (kernel.Principal{Kind: kernel.Service, ID: svc.ID}) {
		t.Fatalf("Lookup = %+v %v, want a service principal", g, err)
	}
}
