package identitytest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/memory"
	"github.com/tradalab/scorix/kernel"
)

func testProfileRoundTrip(t *testing.T, s Users) {
	ctx := context.Background()
	u := user("ana")
	expires := t0.Add(30 * 24 * time.Hour)
	u.EmailVerified, u.Locale, u.ZoneInfo, u.ExpiresAt = true, "vi-VN", "Asia/Ho_Chi_Minh", &expires
	create(t, s, u)
	got, err := s.Get(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	sameUser(t, got, u)
	u.EmailVerified, u.Locale, u.ZoneInfo, u.ExpiresAt = false, "en", "Europe/Paris", nil
	if err := s.Update(ctx, u); err != nil {
		t.Fatal(err)
	}
	got, _ = s.Get(ctx, u.ID)
	sameUser(t, got, u)
	list, _, err := s.List(ctx, identity.UserQuery{})
	if err != nil || len(list) != 1 {
		t.Fatalf("List = %v %v", list, err)
	}
	sameUser(t, list[0], u)
}

func testLastSignIn(t *testing.T, s Users) {
	ctx := context.Background()
	u := user("ana")
	create(t, s, u)
	if got, _ := s.Get(ctx, u.ID); !got.LastSignIn.IsZero() || !got.Idle().Equal(t0) {
		t.Fatalf("a new user's last sign-in = %v, idle since %v; want zero and t0", got.LastSignIn, got.Idle())
	}
	at := t0.Add(48 * time.Hour)
	if err := s.SetLastSignIn(ctx, u.ID, at); err != nil {
		t.Fatal(err)
	}
	u.Name = "Ana stale copy"
	if err := s.Update(ctx, u); err != nil {
		t.Fatal(err)
	}
	got, _ := s.Get(ctx, u.ID)
	if !got.LastSignIn.Equal(at) || got.Name != "Ana stale copy" || !got.Idle().Equal(at) {
		t.Fatalf("after an Update from a stale copy: last sign-in %v name %q, want %v", got.LastSignIn, got.Name, at)
	}
	if err := s.SetLastSignIn(ctx, "nobody", at); !errors.Is(err, identity.ErrNoUser) {
		t.Fatalf("SetLastSignIn(unknown) = %v, want ErrNoUser", err)
	}
}

func reset(n byte, userID string, expires time.Time) identity.PasswordReset {
	return identity.PasswordReset{TokenHash: id(n), UserID: userID, Expires: expires}
}

func testResetOnce(t *testing.T, s Users) {
	ctx := context.Background()
	create(t, s, user("ana"))
	for _, r := range []identity.PasswordReset{reset(1, "id-ana", t0.Add(30*time.Minute)), reset(2, "id-ana", t0.Add(time.Minute))} {
		if err := s.PutReset(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.ConsumeReset(ctx, id(1), t0)
	if err != nil || got.UserID != "id-ana" || !got.Used.Equal(t0) || !got.Expires.Equal(t0.Add(30*time.Minute)) {
		t.Fatalf("ConsumeReset = %+v %v", got, err)
	}
	if _, err := s.ConsumeReset(ctx, id(1), t0); !errors.Is(err, identity.ErrNoReset) {
		t.Fatalf("second ConsumeReset = %v, want ErrNoReset", err)
	}
	if _, err := s.ConsumeReset(ctx, id(2), t0.Add(time.Minute)); !errors.Is(err, identity.ErrNoReset) {
		t.Fatalf("ConsumeReset at expiry = %v, want ErrNoReset", err)
	}
	got.Used = time.Time{}
	if err := s.PutReset(ctx, got); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ConsumeReset(ctx, id(1), t0); err != nil {
		t.Fatalf("a restored link = %v, want it usable", err)
	}
	if err := s.PutReset(ctx, reset(3, "id-ana", t0.Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	if n, err := s.SweepResets(ctx, t0.Add(time.Minute)); err != nil || n != 2 {
		t.Fatalf("SweepResets = %d %v, want 2", n, err)
	}
	if err := s.Delete(ctx, "id-ana"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ConsumeReset(ctx, id(3), t0); !errors.Is(err, identity.ErrNoReset) {
		t.Fatalf("a deleted user's link = %v, want ErrNoReset", err)
	}
}

func testDropResets(t *testing.T, s Users) {
	ctx := context.Background()
	create(t, s, user("ana"), user("bo"))
	for _, r := range []identity.PasswordReset{reset(1, "id-ana", t0.Add(time.Hour)), reset(2, "id-ana", t0.Add(time.Hour)), reset(3, "id-bo", t0.Add(time.Hour))} {
		if err := s.PutReset(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.DropResets(ctx, "id-ana"); err != nil {
		t.Fatal(err)
	}
	for _, n := range []byte{1, 2} {
		if _, err := s.ConsumeReset(ctx, id(n), t0); !errors.Is(err, identity.ErrNoReset) {
			t.Fatalf("a dropped link %d = %v, want ErrNoReset", n, err)
		}
	}
	if _, err := s.ConsumeReset(ctx, id(3), t0); err != nil {
		t.Fatalf("another user's link was dropped: %v", err)
	}
}

func testExpiredStampsEnd(t *testing.T, s Users) {
	ctx := context.Background()
	c := &clock{now: t0}
	u := user("ana")
	expires := t0.Add(time.Hour)
	u.ExpiresAt = &expires
	create(t, s, u)
	stamps := &identity.UserStamps{Users: s, Now: c.Now}
	ss := sessions(memory.NewSessions(), c)
	ss.Stamps = stamps
	secret, err := ss.Start(ctx, identity.Session{Principal: kernel.Principal{Kind: kernel.User, ID: u.ID}})
	if err != nil {
		t.Fatal(err)
	}
	c.Add(time.Hour)
	if _, err := ss.Get(ctx, secret); !errors.Is(err, identity.ErrUserGone) {
		t.Fatalf("Get after the account expired = %v, want ErrUserGone", err)
	}
}
