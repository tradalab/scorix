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

// PasskeysBackend opens a fresh empty PasskeyStore for each test.
type PasskeysBackend struct {
	New func(t *testing.T) identity.PasskeyStore
}

// RunPasskeys runs the passkey suite against b.
func RunPasskeys(t *testing.T, b PasskeysBackend) {
	run(t, map[string]func(*testing.T, identity.PasskeyStore){
		"TestAStoredPasskeyComesBackWhole":                testPasskeyRoundTrip,
		"TestACredentialIDIsStoredOnce":                   testPasskeyTaken,
		"TestAnUnknownPasskeyIsErrNoPasskey":              testUnknownPasskey,
		"TestListGivesOneUsersPasskeysOldestFirst":        testPasskeysOfUser,
		"TestTheSignCountOnlyMovesForward":                testSignCount,
		"TestAPasskeyThatAlwaysCountsZeroKeepsWorking":    testSignCountZero,
		"TestOnlyOneOfManyConcurrentUsesOfACountWins":     testSignCountRace,
		"TestASignCountPastTwoToThe31StillAdvances":       testSignCountHigh,
		"TestRenameAndDeleteTouchOnlyTheOwnersPasskey":    testPasskeyOwner,
		"TestDeleteAllTakesOnlyThatUsersPasskeys":         testDeleteAllPasskeys,
		"TestAPasskeyWithoutTransportsListsNoTransports":  testPasskeyNoTransports,
		"TestTheStoredPasskeyIsACopyTheCallerCannotAlter": testPasskeyCopy,
		"TestCountGivesEachUsersPasskeysInOneRead":        testCountPasskeys,
	}, func(t *testing.T) identity.PasskeyStore { return b.New(t) })
}

func passkey(n byte, userID string) identity.Passkey {
	return identity.Passkey{
		UserID:         userID,
		CredentialID:   []byte{0xc0, n, 0x00, 0xff, n},
		PublicKey:      []byte{0xa5, 0x01, 0x02, 0x03, 0x26, n},
		SignCount:      7,
		Transports:     []string{"internal", "hybrid"},
		Attachment:     identity.AttachmentCrossPlatform,
		AAGUID:         bytes.Repeat([]byte{n}, 16),
		BackupEligible: true,
		BackupState:    n%2 == 0,
		Label:          "laptop " + string('a'+n),
		Created:        t0.Add(time.Duration(n) * time.Minute),
	}
}

func samePasskey(t *testing.T, got, want identity.Passkey) {
	t.Helper()
	switch {
	case got.UserID != want.UserID, !bytes.Equal(got.CredentialID, want.CredentialID), !bytes.Equal(got.PublicKey, want.PublicKey):
		t.Fatalf("passkey = %+v, want %+v", got, want)
	case got.SignCount != want.SignCount, !slices.Equal(got.Transports, want.Transports), !bytes.Equal(got.AAGUID, want.AAGUID):
		t.Fatalf("passkey = %+v, want %+v", got, want)
	case got.BackupEligible != want.BackupEligible, got.BackupState != want.BackupState, got.Label != want.Label, got.Attachment != want.Attachment:
		t.Fatalf("passkey = %+v, want %+v", got, want)
	case !got.Created.Equal(want.Created), !got.LastUsed.Equal(want.LastUsed):
		t.Fatalf("passkey times = %v %v, want %v %v", got.Created, got.LastUsed, want.Created, want.LastUsed)
	}
}

func putPasskey(t *testing.T, s identity.PasskeyStore, p identity.Passkey) {
	t.Helper()
	if err := s.Put(context.Background(), p); err != nil {
		t.Fatal(err)
	}
}

func testPasskeyRoundTrip(t *testing.T, s identity.PasskeyStore) {
	p := passkey(1, "ana")
	putPasskey(t, s, p)
	got, err := s.ByCredentialID(context.Background(), p.CredentialID)
	if err != nil {
		t.Fatal(err)
	}
	samePasskey(t, got, p)
}

func testPasskeyTaken(t *testing.T, s identity.PasskeyStore) {
	putPasskey(t, s, passkey(1, "ana"))
	again := passkey(1, "bo")
	if err := s.Put(context.Background(), again); !errors.Is(err, identity.ErrPasskeyTaken) {
		t.Fatalf("a second Put of one credential id = %v, want ErrPasskeyTaken", err)
	}
	got, err := s.ByCredentialID(context.Background(), again.CredentialID)
	if err != nil || got.UserID != "ana" {
		t.Fatalf("the passkey belongs to %q (%v), want ana", got.UserID, err)
	}
}

func testUnknownPasskey(t *testing.T, s identity.PasskeyStore) {
	ctx := context.Background()
	if _, err := s.ByCredentialID(ctx, []byte("nope")); !errors.Is(err, identity.ErrNoPasskey) {
		t.Fatalf("ByCredentialID = %v, want ErrNoPasskey", err)
	}
	if err := s.UpdateSignCount(ctx, []byte("nope"), 9, false, t0); !errors.Is(err, identity.ErrNoPasskey) {
		t.Fatalf("UpdateSignCount = %v, want ErrNoPasskey", err)
	}
	if err := s.Rename(ctx, "ana", []byte("nope"), "x"); !errors.Is(err, identity.ErrNoPasskey) {
		t.Fatalf("Rename = %v, want ErrNoPasskey", err)
	}
	if err := s.Delete(ctx, "ana", []byte("nope")); !errors.Is(err, identity.ErrNoPasskey) {
		t.Fatalf("Delete = %v, want ErrNoPasskey", err)
	}
	list, err := s.List(ctx, "ana")
	if err != nil || list == nil || len(list) != 0 {
		t.Fatalf("List of a user without passkeys = %v %v, want an empty list", list, err)
	}
}

func testPasskeysOfUser(t *testing.T, s identity.PasskeyStore) {
	putPasskey(t, s, passkey(3, "ana"))
	putPasskey(t, s, passkey(1, "ana"))
	putPasskey(t, s, passkey(2, "bo"))
	list, err := s.List(context.Background(), "ana")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 {
		t.Fatalf("ana has %d passkeys, want 2", len(list))
	}
	samePasskey(t, list[0], passkey(1, "ana"))
	samePasskey(t, list[1], passkey(3, "ana"))
}

func testSignCount(t *testing.T, s identity.PasskeyStore) {
	ctx := context.Background()
	p := passkey(1, "ana")
	putPasskey(t, s, p)
	at := t0.Add(time.Hour)
	if err := s.UpdateSignCount(ctx, p.CredentialID, 8, false, at); err != nil {
		t.Fatal(err)
	}
	for _, n := range []uint32{8, 3, 0} {
		if err := s.UpdateSignCount(ctx, p.CredentialID, n, true, at.Add(time.Minute)); !errors.Is(err, identity.ErrSignCountStale) {
			t.Fatalf("UpdateSignCount(%d) after 8 = %v, want ErrSignCountStale", n, err)
		}
	}
	got, err := s.ByCredentialID(ctx, p.CredentialID)
	if err != nil {
		t.Fatal(err)
	}
	if got.SignCount != 8 || got.BackupState || !got.LastUsed.Equal(at) {
		t.Fatalf("after updates the passkey has count %d, backup state %v, last used %v; want 8, false, %v", got.SignCount, got.BackupState, got.LastUsed, at)
	}
}

func testSignCountZero(t *testing.T, s identity.PasskeyStore) {
	ctx := context.Background()
	p := passkey(1, "ana")
	p.SignCount = 0
	putPasskey(t, s, p)
	for i := range 3 {
		if err := s.UpdateSignCount(ctx, p.CredentialID, 0, true, t0.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatalf("use %d of a passkey that never counts = %v", i, err)
		}
	}
	got, err := s.ByCredentialID(ctx, p.CredentialID)
	if err != nil || !got.BackupState || !got.LastUsed.Equal(t0.Add(2*time.Minute)) {
		t.Fatalf("after three uses the passkey is %+v (%v)", got, err)
	}
}

func testSignCountHigh(t *testing.T, s identity.PasskeyStore) {
	ctx := context.Background()
	p := passkey(1, "ana")
	putPasskey(t, s, p)
	for _, n := range []uint32{3_000_000_000, 4_294_967_295} {
		if err := s.UpdateSignCount(ctx, p.CredentialID, n, false, t0); err != nil {
			t.Fatalf("UpdateSignCount(%d) = %v", n, err)
		}
	}
	if err := s.UpdateSignCount(ctx, p.CredentialID, 0, false, t0); !errors.Is(err, identity.ErrSignCountStale) {
		t.Fatalf("UpdateSignCount(0) after the top count = %v, want ErrSignCountStale", err)
	}
	got, err := s.ByCredentialID(ctx, p.CredentialID)
	if err != nil || got.SignCount != 4_294_967_295 {
		t.Fatalf("sign count = %d %v, want 4294967295", got.SignCount, err)
	}
}

func testSignCountRace(t *testing.T, s identity.PasskeyStore) {
	p := passkey(1, "ana")
	putPasskey(t, s, p)
	var (
		wg   sync.WaitGroup
		wins atomic.Int32
	)
	for range 8 {
		wg.Go(func() {
			err := s.UpdateSignCount(context.Background(), p.CredentialID, 9, false, t0)
			switch {
			case err == nil:
				wins.Add(1)
			case !errors.Is(err, identity.ErrSignCountStale):
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("%d concurrent uses of count 9 won, want 1", wins.Load())
	}
}

func testPasskeyOwner(t *testing.T, s identity.PasskeyStore) {
	ctx := context.Background()
	p := passkey(1, "ana")
	putPasskey(t, s, p)
	if err := s.Rename(ctx, "bo", p.CredentialID, "mine now"); !errors.Is(err, identity.ErrNoPasskey) {
		t.Fatalf("bo renaming ana's passkey = %v, want ErrNoPasskey", err)
	}
	if err := s.Delete(ctx, "bo", p.CredentialID); !errors.Is(err, identity.ErrNoPasskey) {
		t.Fatalf("bo deleting ana's passkey = %v, want ErrNoPasskey", err)
	}
	if err := s.Rename(ctx, "ana", p.CredentialID, "work phone"); err != nil {
		t.Fatal(err)
	}
	got, err := s.ByCredentialID(ctx, p.CredentialID)
	if err != nil || got.Label != "work phone" {
		t.Fatalf("the renamed passkey is labelled %q (%v)", got.Label, err)
	}
	if err := s.Delete(ctx, "ana", p.CredentialID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ByCredentialID(ctx, p.CredentialID); !errors.Is(err, identity.ErrNoPasskey) {
		t.Fatalf("a deleted passkey = %v, want ErrNoPasskey", err)
	}
}

func testDeleteAllPasskeys(t *testing.T, s identity.PasskeyStore) {
	ctx := context.Background()
	putPasskey(t, s, passkey(1, "ana"))
	putPasskey(t, s, passkey(2, "ana"))
	putPasskey(t, s, passkey(3, "bo"))
	n, err := s.DeleteAll(ctx, "ana")
	if err != nil || n != 2 {
		t.Fatalf("DeleteAll = %d %v, want 2", n, err)
	}
	if list, _ := s.List(ctx, "ana"); len(list) != 0 {
		t.Fatalf("ana still has %d passkeys", len(list))
	}
	if list, _ := s.List(ctx, "bo"); len(list) != 1 {
		t.Fatalf("bo has %d passkeys after ana's were deleted, want 1", len(list))
	}
}

func testPasskeyNoTransports(t *testing.T, s identity.PasskeyStore) {
	p := passkey(1, "ana")
	p.Transports, p.AAGUID = nil, nil
	putPasskey(t, s, p)
	got, err := s.ByCredentialID(context.Background(), p.CredentialID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Transports == nil || len(got.Transports) != 0 || len(got.AAGUID) != 0 {
		t.Fatalf("transports %v aaguid %v, want an empty list and no aaguid", got.Transports, got.AAGUID)
	}
}

func testPasskeyCopy(t *testing.T, s identity.PasskeyStore) {
	p := passkey(1, "ana")
	putPasskey(t, s, p)
	p.PublicKey[0], p.Transports[0] = 0, "usb"
	got, err := s.ByCredentialID(context.Background(), p.CredentialID)
	if err != nil {
		t.Fatal(err)
	}
	samePasskey(t, got, passkey(1, "ana"))
}

func testCountPasskeys(t *testing.T, s identity.PasskeyStore) {
	for i, u := range []string{"ana", "ana", "bo", "cy"} {
		putPasskey(t, s, passkey(byte(i+1), u))
	}
	got, err := s.Count(context.Background(), []string{"ana", "bo", "dee"})
	if err != nil || len(got) != 2 || got["ana"] != 2 || got["bo"] != 1 {
		t.Fatalf("Count = %v %v, want ana 2 and bo 1", got, err)
	}
	if none, err := s.Count(context.Background(), nil); err != nil || len(none) != 0 {
		t.Fatalf("Count of no one = %v %v", none, err)
	}
}
