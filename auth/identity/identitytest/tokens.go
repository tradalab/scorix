package identitytest

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/tradalab/scorix/auth/identity"
)

// TokensBackend opens a fresh empty TokenStore for each test.
type TokensBackend struct {
	New func(t *testing.T) identity.TokenStore
}

// RunTokens runs the access token suite against b.
func RunTokens(t *testing.T, b TokensBackend) {
	run(t, map[string]func(*testing.T, identity.TokenStore){
		"TestAStoredTokenComesBackWhole":         testTokenRoundTrip,
		"TestAnUnknownTokenIsErrNoToken":         testUnknownToken,
		"TestTouchOnlyMovesLastUsedForward":      testTouchToken,
		"TestTokensListsOneUsersInCreationOrder": testTokensOfUser,
		"TestDeleteTokensTakesOnlyThatUsers":     testDeleteTokens,
	}, func(t *testing.T) identity.TokenStore { return b.New(t) })
}

func token(n byte, userID string) identity.Token {
	return identity.Token{
		Hash:      codeHash(n),
		UserID:    userID,
		Name:      "deploy " + string('a'+n),
		Abilities: []string{"orders.read", "orders.write"},
		Expires:   t0.Add(30 * 24 * time.Hour),
		Created:   t0.Add(time.Duration(n) * time.Minute),
	}
}

func sameToken(t *testing.T, got, want identity.Token) {
	t.Helper()
	switch {
	case got.Hash != want.Hash, got.UserID != want.UserID, got.Name != want.Name, !slices.Equal(got.Abilities, want.Abilities):
		t.Fatalf("token = %+v, want %+v", got, want)
	case !got.Expires.Equal(want.Expires), !got.LastUsed.Equal(want.LastUsed), !got.Created.Equal(want.Created):
		t.Fatalf("token times = %v %v %v, want %v %v %v", got.Expires, got.LastUsed, got.Created, want.Expires, want.LastUsed, want.Created)
	}
}

func testTokenRoundTrip(t *testing.T, s identity.TokenStore) {
	ctx := context.Background()
	tok := token(1, "ana")
	if err := s.PutToken(ctx, tok); err != nil {
		t.Fatal(err)
	}
	got, err := s.Token(ctx, tok.Hash)
	if err != nil {
		t.Fatal(err)
	}
	sameToken(t, got, tok)
	never := token(2, "ana")
	never.Expires, never.Abilities = time.Time{}, nil
	if err := s.PutToken(ctx, never); err != nil {
		t.Fatal(err)
	}
	got, err = s.Token(ctx, never.Hash)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Expires.IsZero() || len(got.Abilities) != 0 {
		t.Fatalf("a token without expiry or abilities came back as %+v", got)
	}
}

func testUnknownToken(t *testing.T, s identity.TokenStore) {
	ctx := context.Background()
	if _, err := s.Token(ctx, codeHash(7)); !errors.Is(err, identity.ErrNoToken) {
		t.Fatalf("Token = %v, want ErrNoToken", err)
	}
	if err := s.DeleteToken(ctx, codeHash(7)); !errors.Is(err, identity.ErrNoToken) {
		t.Fatalf("DeleteToken = %v, want ErrNoToken", err)
	}
	if err := s.Touch(ctx, codeHash(7), t0); err != nil {
		t.Fatalf("Touch of an unknown token = %v, want nil", err)
	}
}

func testTouchToken(t *testing.T, s identity.TokenStore) {
	ctx := context.Background()
	tok := token(1, "ana")
	if err := s.PutToken(ctx, tok); err != nil {
		t.Fatal(err)
	}
	later := t0.Add(time.Hour)
	for _, at := range []time.Time{later, t0} {
		if err := s.Touch(ctx, tok.Hash, at); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.Token(ctx, tok.Hash)
	if err != nil || !got.LastUsed.Equal(later) {
		t.Fatalf("LastUsed = %v %v, want %v", got.LastUsed, err, later)
	}
	if err := s.DeleteToken(ctx, tok.Hash); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Token(ctx, tok.Hash); !errors.Is(err, identity.ErrNoToken) {
		t.Fatalf("a revoked token = %v, want ErrNoToken", err)
	}
}

func testTokensOfUser(t *testing.T, s identity.TokenStore) {
	ctx := context.Background()
	for _, tok := range []identity.Token{token(3, "ana"), token(1, "ana"), token(2, "bo"), token(4, "ana")} {
		if err := s.PutToken(ctx, tok); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.Tokens(ctx, "ana")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tok := range got {
		names = append(names, tok.Name)
	}
	if want := []string{"deploy b", "deploy d", "deploy e"}; !slices.Equal(names, want) {
		t.Fatalf("Tokens(ana) = %v, want %v", names, want)
	}
	if none, err := s.Tokens(ctx, "cy"); err != nil || len(none) != 0 {
		t.Fatalf("Tokens(cy) = %+v %v, want none", none, err)
	}
}

func testDeleteTokens(t *testing.T, s identity.TokenStore) {
	ctx := context.Background()
	for _, tok := range []identity.Token{token(1, "ana"), token(2, "ana"), token(3, "bo")} {
		if err := s.PutToken(ctx, tok); err != nil {
			t.Fatal(err)
		}
	}
	n, err := s.DeleteTokens(ctx, "ana")
	if err != nil || n != 2 {
		t.Fatalf("DeleteTokens = %d %v, want 2", n, err)
	}
	if _, err := s.Token(ctx, codeHash(3)); err != nil {
		t.Fatalf("bo's token after deleting ana's = %v", err)
	}
}
