package identity_test

import (
	"bytes"
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/identitytest"
	"github.com/tradalab/scorix/auth/identity/memory"
	"github.com/tradalab/scorix/auth/identity/totp"
)

func TestMemoryMFA(t *testing.T) {
	identitytest.RunMFA(t, identitytest.MFABackend{New: func(*testing.T) identity.MFAStore { return memory.NewMFA() }})
}

func newMFA(c *fakeClock) (*identity.MFA, *memory.Users) {
	creds := memory.NewUsers()
	return &identity.MFA{Store: memory.NewMFA(), Throttle: &identity.Throttler{Creds: creds, Now: c.Now}, Now: c.Now}, creds
}

func enroll(t *testing.T, m *identity.MFA, c *fakeClock) []byte {
	t.Helper()
	secret, uri, err := identity.EnrollTOTP("Scorix App", identity.User{Login: "ana@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(uri, "otpauth://totp/Scorix%20App:ana%40example.com?secret=") {
		t.Fatalf("uri = %s", uri)
	}
	if err := m.ConfirmTOTP(context.Background(), "ana", secret, totp.Code(secret, c.now), "phone"); err != nil {
		t.Fatal(err)
	}
	return secret
}

func TestATOTPCodeIsAcceptedOnceAndNotReplayed(t *testing.T) {
	ctx := context.Background()
	c := &fakeClock{now: start}
	m, _ := newMFA(c)
	secret := enroll(t, m, c)
	if err := m.CheckTOTP(ctx, "ana", totp.Code(secret, c.now)); !errors.Is(err, identity.ErrMFAFailed) {
		t.Fatalf("the code used to confirm enrolment = %v, want ErrMFAFailed", err)
	}
	c.now = c.now.Add(totp.Period)
	code := totp.Code(secret, c.now)
	if err := m.CheckTOTP(ctx, "ana", code); err != nil {
		t.Fatalf("a fresh code = %v", err)
	}
	if err := m.CheckTOTP(ctx, "ana", code); !errors.Is(err, identity.ErrMFAFailed) {
		t.Fatalf("the same code again = %v, want ErrMFAFailed", err)
	}
}

func TestConfirmTOTPStoresNothingOnAWrongCode(t *testing.T) {
	ctx := context.Background()
	c := &fakeClock{now: start}
	m, _ := newMFA(c)
	secret, _, err := identity.EnrollTOTP("Scorix", identity.User{Login: "ana"})
	if err != nil {
		t.Fatal(err)
	}
	wrong := totp.Code(secret, c.now.Add(10*totp.Period))
	if err := m.ConfirmTOTP(ctx, "ana", secret, wrong, "phone"); !errors.Is(err, identity.ErrMFAFailed) {
		t.Fatalf("ConfirmTOTP = %v, want ErrMFAFailed", err)
	}
	if _, err := m.Store.Factor(ctx, "ana", identity.FactorTOTP); !errors.Is(err, identity.ErrNoFactor) {
		t.Fatalf("Factor = %v, want ErrNoFactor", err)
	}
}

func TestWrongMFACodesAreThrottledPerUser(t *testing.T) {
	ctx := context.Background()
	c := &fakeClock{now: start}
	m, creds := newMFA(c)
	secret := enroll(t, m, c)
	for range 5 {
		if err := m.CheckTOTP(ctx, "ana", "000000"); !errors.Is(err, identity.ErrMFAFailed) {
			t.Fatalf("a wrong code = %v, want ErrMFAFailed", err)
		}
	}
	th, err := creds.Throttle(ctx, identity.MFAKey("ana"))
	if err != nil || th.Fails != 5 {
		t.Fatalf("throttle of %s = %+v %v, want 5 failures", identity.MFAKey("ana"), th, err)
	}
	next := totp.Code(secret, c.now.Add(totp.Period))
	var throttled *identity.ThrottledError
	if err := m.CheckTOTP(ctx, "ana", next); !errors.As(err, &throttled) || throttled.Wait <= 0 {
		t.Fatalf("a right code while throttled = %v, want a ThrottledError", err)
	}
	if err := m.UseRecoveryCode(ctx, "ana", "anything"); !errors.As(err, &throttled) {
		t.Fatalf("a recovery code while throttled = %v, want a ThrottledError", err)
	}
	if err := m.CheckTOTP(ctx, "bo", "000000"); !errors.Is(err, identity.ErrMFAFailed) {
		t.Fatalf("another user = %v, want ErrMFAFailed, not throttled", err)
	}
	c.now = c.now.Add(throttled.Wait)
	if err := m.CheckTOTP(ctx, "ana", next); err != nil {
		t.Fatalf("a right code after the wait = %v", err)
	}
	if th, _ := creds.Throttle(ctx, identity.MFAKey("ana")); th.Fails != 0 {
		t.Fatalf("a right code left %d failures", th.Fails)
	}
}

func TestMFAKeyIsPerUserAndApartFromSignInKeys(t *testing.T) {
	if identity.MFAKey("ana") != "mfa:ana" || identity.MFAKey("ana") == identity.AccountKey("ana") || identity.MFAKey("ana") == identity.MFAKey("bo") {
		t.Fatalf("MFAKey(ana) = %s", identity.MFAKey("ana"))
	}
}

func TestRecoveryCodesAreTenReadableSixtyBitCodes(t *testing.T) {
	codes, hashes, err := identity.NewRecoveryCodes()
	if err != nil {
		t.Fatal(err)
	}
	if len(codes) != identity.RecoveryCodeCount || len(hashes) != identity.RecoveryCodeCount || identity.RecoveryCodeCount != 10 {
		t.Fatalf("%d codes, %d hashes, want 10", len(codes), len(hashes))
	}
	shape := regexp.MustCompile(`^[0-9a-hjkmnp-tv-z]{4}-[0-9a-hjkmnp-tv-z]{4}-[0-9a-hjkmnp-tv-z]{4}$`)
	seen := map[string]bool{}
	for i, code := range codes {
		if !shape.MatchString(code) || seen[code] {
			t.Errorf("code %q is misshapen or repeated", code)
		}
		seen[code] = true
		if !identity.RecoveryCodeMatches(hashes[i], code) {
			t.Errorf("hash %d is not the hash of its code", i)
		}
	}
	if identity.HashRecoveryCode("1O2I-3L4a-bcde") != identity.HashRecoveryCode(" 1021 314a bcde") {
		t.Error("case, dashes, spaces and look-alike letters changed the hash")
	}
}

func TestARecoveryCodeWorksOnce(t *testing.T) {
	ctx := context.Background()
	c := &fakeClock{now: start}
	m, _ := newMFA(c)
	codes, hashes, err := identity.NewRecoveryCodes()
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Store.SetRecoveryCodes(ctx, "ana", hashes); err != nil {
		t.Fatal(err)
	}
	if err := m.UseRecoveryCode(ctx, "ana", strings.ToUpper(codes[3])); err != nil {
		t.Fatalf("a fresh recovery code = %v", err)
	}
	if err := m.UseRecoveryCode(ctx, "ana", codes[3]); !errors.Is(err, identity.ErrMFAFailed) {
		t.Fatalf("a spent recovery code = %v, want ErrMFAFailed", err)
	}
	if err := m.UseRecoveryCode(ctx, "bo", codes[4]); !errors.Is(err, identity.ErrMFAFailed) {
		t.Fatalf("ana's code for bo = %v, want ErrMFAFailed", err)
	}
	stored, err := m.Store.RecoveryCodes(ctx, "ana")
	if err != nil {
		t.Fatal(err)
	}
	used := 0
	for _, rc := range stored {
		if !rc.Used.IsZero() {
			used++
			if !rc.Used.Equal(c.now) {
				t.Errorf("Used = %v, want %v", rc.Used, c.now)
			}
		}
	}
	if used != 1 {
		t.Fatalf("%d codes spent, want 1", used)
	}
}

func TestAThrottledErrorSaysHowLongToWait(t *testing.T) {
	err := &identity.ThrottledError{Wait: 1500 * time.Millisecond}
	if !strings.Contains(err.Error(), "2s") {
		t.Fatalf("Error() = %q", err.Error())
	}
}

func TestRecoveryCodesAreStoredSalted(t *testing.T) {
	ctx := context.Background()
	m, _ := newMFA(&fakeClock{now: start})
	codes, hashes, err := identity.NewRecoveryCodes()
	if err != nil {
		t.Fatal(err)
	}
	for i, h := range hashes {
		bare := identity.HashRecoveryCode(codes[i])
		if !bytes.HasPrefix(h, []byte("$argon2id$")) || bytes.Contains(h, bare[:]) {
			t.Fatalf("hash %d = %q, want an argon2id hash, never the bare SHA-256", i, h)
		}
	}
	again, err := identity.SaltRecoveryCode(codes[0])
	if err != nil || bytes.Equal(again, hashes[0]) || !identity.RecoveryCodeMatches(again, codes[0]) {
		t.Fatalf("salting a code twice = %x %v, want a different value that still matches", again, err)
	}
	if identity.RecoveryCodeMatches(hashes[0], codes[1]) {
		t.Fatal("one code's salted hash matched another code")
	}
	legacy := identity.HashRecoveryCode("abcd-efgh-jkmn")
	if err := m.Store.SetRecoveryCodes(ctx, "ana", append(hashes, legacy[:])); err != nil {
		t.Fatal(err)
	}
	if err := m.UseRecoveryCode(ctx, "ana", "ABCD-EFGH-JKMN"); err != nil {
		t.Fatalf("a code stored before salting = %v, want it to still work", err)
	}
	if err := m.UseRecoveryCode(ctx, "ana", codes[5]); err != nil {
		t.Fatalf("a salted code = %v", err)
	}
}

func TestMemoryNotices(t *testing.T) {
	identitytest.RunNotices(t, identitytest.NoticesBackend{New: func(*testing.T) identity.NoticeStore { return memory.NewNotices() }})
}
