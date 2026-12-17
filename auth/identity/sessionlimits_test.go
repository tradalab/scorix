package identity_test

import (
	"context"
	"testing"
	"time"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/memory"
	"github.com/tradalab/scorix/kernel"
)

func TestAnMFASessionLastsAsLongAsASingleFactorOneUnlessCapped(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	s := identity.NewSessions(memory.NewSessions())
	s.MFAACR, s.Now = "mfa", func() time.Time { return now }
	ana := kernel.Principal{Kind: kernel.User, ID: "ana"}
	start := func(info kernel.AuthInfo) string {
		secret, err := s.Start(context.Background(), identity.Session{Principal: ana, Info: info})
		if err != nil {
			t.Fatal(err)
		}
		return secret
	}
	live := func(secret string) bool {
		_, err := s.Get(context.Background(), secret)
		return err == nil
	}
	lifetime := func(secret string) time.Duration {
		sess, err := s.Get(context.Background(), secret)
		if err != nil {
			t.Fatal(err)
		}
		return sess.Expires.Sub(sess.Created)
	}

	mfa := start(kernel.AuthInfo{Acr: "mfa"})
	if got := lifetime(mfa); got != 7*24*time.Hour {
		t.Fatalf("an uncapped MFA session expires %v after sign-in, want the single-factor 7 days", got)
	}
	now = now.Add(2 * time.Hour)
	if !live(mfa) {
		t.Fatal("an uncapped MFA session ended after two idle hours, under the single-factor 8h")
	}

	s.MFAIdle, s.MFAAbsolute = time.Hour, 24*time.Hour
	capped := start(kernel.AuthInfo{Amr: []string{"pwd", "mfa"}})
	single := start(kernel.AuthInfo{Amr: []string{"pwd"}})
	if got := lifetime(capped); got != 24*time.Hour {
		t.Fatalf("a capped MFA session expires %v after sign-in, want 24h", got)
	}
	now = now.Add(time.Hour + time.Second)
	if live(capped) {
		t.Fatal("a capped MFA session outlived its one idle hour")
	}
	if !live(single) {
		t.Fatal("the MFA cap reached a single-factor session")
	}

	s.Idle, s.Absolute = 30*time.Minute, 12*time.Hour
	if got := lifetime(start(kernel.AuthInfo{Acr: "mfa"})); got != 12*time.Hour {
		t.Fatalf("an MFA cap longer than the session limit won over it: %v", got)
	}
}
