package password_test

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"testing"

	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/bcrypt"

	"github.com/tradalab/scorix/auth/identity/password"
)

func TestAHashVerifiesOnlyItsOwnPassword(t *testing.T) {
	phc, err := password.Hash("correct horse battery staple")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(phc, "$argon2id$v=19$m=19456,t=2,p=1$") {
		t.Fatalf("hash = %q, want argon2id m=19456 t=2 p=1", phc)
	}
	if ok, rehash, err := password.Verify(phc, "correct horse battery staple"); !ok || rehash || err != nil {
		t.Fatalf("Verify(right) = %v %v %v, want true false nil", ok, rehash, err)
	}
	if ok, _, err := password.Verify(phc, "Correct horse battery staple"); ok || err != nil {
		t.Fatalf("Verify(case changed) = %v %v, want false nil", ok, err)
	}
}

func TestTwoHashesOfOnePasswordDiffer(t *testing.T) {
	a, _ := password.Hash("same password")
	b, _ := password.Hash("same password")
	if a == b {
		t.Fatal("two hashes share a salt")
	}
}

func TestTheSaltIsSixteenBytesAndTheTagThirtyTwo(t *testing.T) {
	phc, _ := password.Hash("x")
	f := strings.Split(phc, "$")
	if len(f[4]) != 22 || len(f[5]) != 43 {
		t.Fatalf("salt %q tag %q: want 16 and 32 bytes in unpadded base64", f[4], f[5])
	}
}

func TestAnOlderArgon2idHashAsksForARehash(t *testing.T) {
	salt := []byte("somesaltsomesalt")
	key := argon2.IDKey([]byte("password"), salt, 1, 4096, 2, 32)
	old := fmt.Sprintf("$argon2id$v=19$m=4096,t=1,p=2$%s$%s", base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(key))
	ok, rehash, err := password.Verify(old, "password")
	if err != nil {
		t.Fatal(err)
	}
	if !ok || !rehash {
		t.Fatalf("Verify(older params) = ok %v rehash %v, want true true", ok, rehash)
	}
}

func TestABcryptHashVerifiesAndAsksForARehash(t *testing.T) {
	h, err := bcrypt.GenerateFromPassword([]byte("htpasswd secret"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	if ok, rehash, err := password.Verify(string(h), "htpasswd secret"); !ok || !rehash || err != nil {
		t.Fatalf("Verify(bcrypt) = %v %v %v, want true true nil", ok, rehash, err)
	}
	if ok, rehash, err := password.Verify(string(h), "wrong"); ok || rehash || err != nil {
		t.Fatalf("Verify(bcrypt, wrong) = %v %v %v, want false false nil", ok, rehash, err)
	}
}

func TestAMalformedOrCostlyHashIsAnErrorNotAMatch(t *testing.T) {
	for _, phc := range []string{
		"",
		"plaintext",
		"$argon2i$v=19$m=19456,t=2,p=1$c29tZXNhbHRzb21lc2FsdA$GpZ3sK/oH9p7VIiV56G/64Zo/8GaUw434IimaPqxwCo",
		"$argon2id$v=16$m=19456,t=2,p=1$c29tZXNhbHRzb21lc2FsdA$GpZ3sK/oH9p7VIiV56G/64Zo/8GaUw434IimaPqxwCo",
		"$argon2id$v=19$m=19456,t=0,p=1$c29tZXNhbHRzb21lc2FsdA$GpZ3sK/oH9p7VIiV56G/64Zo/8GaUw434IimaPqxwCo",
		"$argon2id$v=19$m=19456,t=2,p=0$c29tZXNhbHRzb21lc2FsdA$GpZ3sK/oH9p7VIiV56G/64Zo/8GaUw434IimaPqxwCo",
		"$argon2id$v=19$m=4294967295,t=2,p=1$c29tZXNhbHRzb21lc2FsdA$GpZ3sK/oH9p7VIiV56G/64Zo/8GaUw434IimaPqxwCo",
		"$argon2id$v=19$m=19456,t=2,p=1$c29tZXNhbHRzb21lc2FsdA$",
		"$2a$31$aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	} {
		ok, _, err := password.Verify(phc, "password")
		if ok || !errors.Is(err, password.ErrUnknownHash) {
			t.Errorf("Verify(%q) = %v %v, want false ErrUnknownHash", phc, ok, err)
		}
	}
}

func FuzzVerifyNeverPanicsOnAnyStoredHash(f *testing.F) {
	good, _ := password.Hash("seed")
	bc, _ := bcrypt.GenerateFromPassword([]byte("seed"), bcrypt.MinCost)
	f.Add(good, "seed")
	f.Add(string(bc), "seed")
	f.Add("$argon2id$v=19$m=8,t=1,p=1$c29tZXNhbHQ$c29tZXNhbHRzb21lc2FsdA", "")
	f.Add("$argon2id$v=19$m=,t=,p=$$", "x")
	f.Add("$2y$04$", "x")
	f.Fuzz(func(t *testing.T, phc, pw string) {
		ok, rehash, err := password.Verify(phc, pw)
		if err != nil && (ok || rehash) {
			t.Fatalf("Verify(%q) = %v %v with error %v", phc, ok, rehash, err)
		}
	})
}
