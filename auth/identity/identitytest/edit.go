package identitytest

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/tradalab/scorix/auth/identity"
)

func testConcurrentEdits(t *testing.T, s Users) {
	ctx := context.Background()
	ana := user("ana")
	ana.Disabled, ana.MustChange, ana.ExpiresAt = false, false, nil
	create(t, s, ana)
	at := time.UnixMicro(time.Now().Add(time.Hour).UnixMicro())
	changes := []func(*identity.User) error{
		func(u *identity.User) error { u.Name = "Ana Le"; return nil },
		func(u *identity.User) error { u.Disabled = true; return nil },
		func(u *identity.User) error { u.ExpiresAt = &at; return nil },
		func(u *identity.User) error { u.MustChange = true; return nil },
		func(u *identity.User) error { u.Locale = "vi"; return nil },
	}
	var wg sync.WaitGroup
	for _, change := range changes {
		wg.Go(func() {
			if _, err := s.Edit(ctx, ana.ID, change); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	got, err := s.Get(ctx, ana.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "Ana Le" || !got.Disabled || got.ExpiresAt == nil || !got.ExpiresAt.Equal(at) || !got.MustChange || got.Locale != "vi" || got.Login != ana.Login {
		t.Fatalf("after five edits at once: %+v", got)
	}
	stop := errors.New("no")
	if _, err := s.Edit(ctx, ana.ID, func(u *identity.User) error { u.Name = "lost"; return stop }); !errors.Is(err, stop) {
		t.Fatalf("an edit that refuses: %v", err)
	}
	if got, _ = s.Get(ctx, ana.ID); got.Name != "Ana Le" {
		t.Fatalf("a refused edit was stored: %q", got.Name)
	}
	if _, err := s.Edit(ctx, "ghost", func(*identity.User) error { return nil }); !errors.Is(err, identity.ErrNoUser) {
		t.Fatalf("editing an unknown user: %v", err)
	}
}

func testRehash(t *testing.T, s Users) {
	re, ok := s.(identity.PasswordRehasher)
	if !ok {
		t.Skip("this backend does not re-hash")
	}
	ctx := context.Background()
	ana := user("ana")
	create(t, s, ana)
	if err := s.SetPassword(ctx, ana.ID, "new"); err != nil {
		t.Fatal(err)
	}
	if done, err := re.RehashPassword(ctx, ana.ID, "old", "old re-hashed"); err != nil || done {
		t.Fatalf("a re-hash of a password changed meanwhile: %v %v", done, err)
	}
	if got, err := s.Password(ctx, ana.ID); err != nil || got != "new" {
		t.Fatalf("the password = %q %v, want the newer one", got, err)
	}
	if done, err := re.RehashPassword(ctx, ana.ID, "new", "new re-hashed"); err != nil || !done {
		t.Fatalf("a re-hash of the current password: %v %v", done, err)
	}
}
