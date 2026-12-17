package identitytest

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tradalab/scorix/auth/identity"
)

// MFABackend opens a fresh empty MFAStore for each test.
type MFABackend struct {
	New func(t *testing.T) identity.MFAStore
}

// RunMFA runs the second factor and recovery code suite against b.
func RunMFA(t *testing.T, b MFABackend) {
	run(t, map[string]func(*testing.T, identity.MFAStore){
		"TestAStoredFactorComesBackWhole":            testFactorRoundTrip,
		"TestAnUnknownFactorIsErrNoFactor":           testUnknownFactor,
		"TestAStepIsTakenOnceAndNeverGoesBack":       testAdvanceStep,
		"TestOnlyOneOfManyConcurrentUsesOfAStepWins": testAdvanceStepRace,
		"TestARecoveryCodeIsSpentOnce":               testRecoveryOnce,
		"TestNewRecoveryCodesReplaceTheOldOnes":      testRecoveryReplace,
		"TestDeleteFactorsTakesFactorsAndRecovery":   testDeleteFactors,
		"TestOneUsersFactorsDoNotReachAnotherUser":   testFactorsPerUser,
		"TestWithTOTPNamesWhoHoldsOneInOneRead":      testWithTOTP,
	}, func(t *testing.T) identity.MFAStore { return b.New(t) })
}

func run[S any](t *testing.T, tests map[string]func(*testing.T, S), open func(*testing.T) S) {
	names := make([]string, 0, len(tests))
	for name := range tests {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		t.Run(name, func(t *testing.T) { tests[name](t, open(t)) })
	}
}

func factor(userID string) identity.Factor {
	return identity.Factor{
		UserID:   userID,
		Kind:     identity.FactorTOTP,
		Secret:   []byte("12345678901234567890"),
		LastStep: 41152263,
		Label:    "phone of " + userID,
		Created:  t0,
	}
}

func sameFactor(t *testing.T, got, want identity.Factor) {
	t.Helper()
	if got.UserID != want.UserID || got.Kind != want.Kind || got.LastStep != want.LastStep || got.Label != want.Label ||
		!bytes.Equal(got.Secret, want.Secret) || !got.Created.Equal(want.Created) {
		t.Fatalf("factor = %+v, want %+v", got, want)
	}
}

func testFactorRoundTrip(t *testing.T, s identity.MFAStore) {
	ctx := context.Background()
	f := factor("ana")
	if err := s.PutFactor(ctx, f); err != nil {
		t.Fatal(err)
	}
	got, err := s.Factor(ctx, "ana", identity.FactorTOTP)
	if err != nil {
		t.Fatal(err)
	}
	sameFactor(t, got, f)
	got.Secret[0] ^= 0xff
	again, err := s.Factor(ctx, "ana", identity.FactorTOTP)
	if err != nil {
		t.Fatal(err)
	}
	sameFactor(t, again, f)
	f.Secret, f.Label, f.LastStep = []byte("another secret value"), "new phone", 7
	if err := s.PutFactor(ctx, f); err != nil {
		t.Fatal(err)
	}
	all, err := s.Factors(ctx, "ana")
	if err != nil || len(all) != 1 {
		t.Fatalf("Factors = %+v %v, want the one replaced factor", all, err)
	}
	sameFactor(t, all[0], f)
}

func testUnknownFactor(t *testing.T, s identity.MFAStore) {
	ctx := context.Background()
	if _, err := s.Factor(ctx, "nobody", identity.FactorTOTP); !errors.Is(err, identity.ErrNoFactor) {
		t.Fatalf("Factor = %v, want ErrNoFactor", err)
	}
	if err := s.AdvanceStep(ctx, "nobody", identity.FactorTOTP, 5); !errors.Is(err, identity.ErrNoFactor) {
		t.Fatalf("AdvanceStep = %v, want ErrNoFactor", err)
	}
	if all, err := s.Factors(ctx, "nobody"); err != nil || len(all) != 0 {
		t.Fatalf("Factors = %+v %v, want none", all, err)
	}
	if err := s.DeleteFactor(ctx, "nobody", identity.FactorTOTP); err != nil {
		t.Fatalf("DeleteFactor of nothing = %v", err)
	}
}

func testAdvanceStep(t *testing.T, s identity.MFAStore) {
	ctx := context.Background()
	f := factor("ana")
	if err := s.PutFactor(ctx, f); err != nil {
		t.Fatal(err)
	}
	for _, step := range []int64{f.LastStep, f.LastStep - 1} {
		if err := s.AdvanceStep(ctx, "ana", identity.FactorTOTP, step); !errors.Is(err, identity.ErrStepUsed) {
			t.Fatalf("AdvanceStep(%d) = %v, want ErrStepUsed", step, err)
		}
	}
	if err := s.AdvanceStep(ctx, "ana", identity.FactorTOTP, f.LastStep+1); err != nil {
		t.Fatal(err)
	}
	if err := s.AdvanceStep(ctx, "ana", identity.FactorTOTP, f.LastStep+1); !errors.Is(err, identity.ErrStepUsed) {
		t.Fatalf("a second AdvanceStep to the same step = %v, want ErrStepUsed", err)
	}
	got, err := s.Factor(ctx, "ana", identity.FactorTOTP)
	if err != nil || got.LastStep != f.LastStep+1 {
		t.Fatalf("LastStep = %d %v, want %d", got.LastStep, err, f.LastStep+1)
	}
}

func testAdvanceStepRace(t *testing.T, s identity.MFAStore) {
	ctx := context.Background()
	f := factor("ana")
	if err := s.PutFactor(ctx, f); err != nil {
		t.Fatal(err)
	}
	var (
		wins atomic.Int32
		wg   sync.WaitGroup
	)
	for range 8 {
		wg.Go(func() {
			err := s.AdvanceStep(ctx, "ana", identity.FactorTOTP, f.LastStep+1)
			switch {
			case err == nil:
				wins.Add(1)
			case !errors.Is(err, identity.ErrStepUsed):
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("%d concurrent uses of one step won, want 1", wins.Load())
	}
}

func codeHash(n byte) [32]byte {
	var h [32]byte
	for i := range h {
		h[i] = n
	}
	return h
}

func recoveryHash(n byte) []byte {
	h := make([]byte, 48)
	for i := range h {
		h[i] = n
	}
	return h
}

func testRecoveryOnce(t *testing.T, s identity.MFAStore) {
	ctx := context.Background()
	if err := s.SetRecoveryCodes(ctx, "ana", [][]byte{recoveryHash(1), recoveryHash(2)}); err != nil {
		t.Fatal(err)
	}
	if err := s.UseRecoveryCode(ctx, "ana", recoveryHash(1), t0); err != nil {
		t.Fatal(err)
	}
	if err := s.UseRecoveryCode(ctx, "ana", recoveryHash(1), t0.Add(time.Second)); !errors.Is(err, identity.ErrNoRecoveryCode) {
		t.Fatalf("a second use = %v, want ErrNoRecoveryCode", err)
	}
	if err := s.UseRecoveryCode(ctx, "ana", recoveryHash(9), t0); !errors.Is(err, identity.ErrNoRecoveryCode) {
		t.Fatalf("an unknown code = %v, want ErrNoRecoveryCode", err)
	}
	if err := s.UseRecoveryCode(ctx, "bo", recoveryHash(2), t0); !errors.Is(err, identity.ErrNoRecoveryCode) {
		t.Fatalf("another user's code = %v, want ErrNoRecoveryCode", err)
	}
	codes, err := s.RecoveryCodes(ctx, "ana")
	if err != nil || len(codes) != 2 {
		t.Fatalf("RecoveryCodes = %+v %v, want 2", codes, err)
	}
	for _, c := range codes {
		switch {
		case bytes.Equal(c.Hash, recoveryHash(1)):
			if !c.Used.Equal(t0) {
				t.Errorf("the spent code's Used = %v, want %v", c.Used, t0)
			}
		case bytes.Equal(c.Hash, recoveryHash(2)):
			if !c.Used.IsZero() {
				t.Errorf("the unspent code's Used = %v, want zero", c.Used)
			}
		default:
			t.Errorf("unexpected code %x", c.Hash)
		}
	}
}

func testRecoveryReplace(t *testing.T, s identity.MFAStore) {
	ctx := context.Background()
	if err := s.SetRecoveryCodes(ctx, "ana", [][]byte{recoveryHash(1), recoveryHash(2)}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetRecoveryCodes(ctx, "ana", [][]byte{recoveryHash(3)}); err != nil {
		t.Fatal(err)
	}
	if err := s.UseRecoveryCode(ctx, "ana", recoveryHash(1), t0); !errors.Is(err, identity.ErrNoRecoveryCode) {
		t.Fatalf("a replaced code = %v, want ErrNoRecoveryCode", err)
	}
	codes, err := s.RecoveryCodes(ctx, "ana")
	if err != nil || len(codes) != 1 || !bytes.Equal(codes[0].Hash, recoveryHash(3)) {
		t.Fatalf("RecoveryCodes = %+v %v, want only the new code", codes, err)
	}
}

func testDeleteFactors(t *testing.T, s identity.MFAStore) {
	ctx := context.Background()
	if err := s.PutFactor(ctx, factor("ana")); err != nil {
		t.Fatal(err)
	}
	if err := s.SetRecoveryCodes(ctx, "ana", [][]byte{recoveryHash(1)}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteFactors(ctx, "ana"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Factor(ctx, "ana", identity.FactorTOTP); !errors.Is(err, identity.ErrNoFactor) {
		t.Fatalf("Factor after DeleteFactors = %v, want ErrNoFactor", err)
	}
	if codes, err := s.RecoveryCodes(ctx, "ana"); err != nil || len(codes) != 0 {
		t.Fatalf("RecoveryCodes after DeleteFactors = %+v %v, want none", codes, err)
	}
}

func testFactorsPerUser(t *testing.T, s identity.MFAStore) {
	ctx := context.Background()
	for _, u := range []string{"ana", "bo"} {
		if err := s.PutFactor(ctx, factor(u)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.DeleteFactor(ctx, "ana", identity.FactorTOTP); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Factor(ctx, "ana", identity.FactorTOTP); !errors.Is(err, identity.ErrNoFactor) {
		t.Fatalf("Factor after DeleteFactor = %v, want ErrNoFactor", err)
	}
	got, err := s.Factor(ctx, "bo", identity.FactorTOTP)
	if err != nil {
		t.Fatal(err)
	}
	sameFactor(t, got, factor("bo"))
}

func testWithTOTP(t *testing.T, s identity.MFAStore) {
	ctx := context.Background()
	for _, u := range []string{"ana", "bo", "cy"} {
		if err := s.PutFactor(ctx, factor(u)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.DeleteFactor(ctx, "bo", identity.FactorTOTP); err != nil {
		t.Fatal(err)
	}
	got, err := s.WithTOTP(ctx, []string{"ana", "bo", "dee"})
	if err != nil || len(got) != 1 || !got["ana"] {
		t.Fatalf("WithTOTP = %v %v, want only ana", got, err)
	}
	if none, err := s.WithTOTP(ctx, nil); err != nil || len(none) != 0 {
		t.Fatalf("WithTOTP of no one = %v %v", none, err)
	}
}
