package identity_test

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"testing"

	"github.com/tradalab/scorix/auth/identity"
)

func TestARecoveryCodeIsKeptAsAPasswordHashAndOldFormatsStillVerify(t *testing.T) {
	codes, hashes, err := identity.NewRecoveryCodes()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(hashes[0], []byte("$argon2id$")) {
		t.Fatalf("a new recovery code is kept as %q, not an argon2id hash", hashes[0][:min(16, len(hashes[0]))])
	}
	if !identity.RecoveryCodeMatches(hashes[0], codes[0]) || identity.RecoveryCodeMatches(hashes[0], codes[1]) {
		t.Fatal("an argon2id recovery code does not verify as its own and only its own")
	}
	const code = "abcd-efgh-jkmn"
	salt := bytes.Repeat([]byte{7}, 16)
	mac := hmac.New(sha256.New, salt)
	mac.Write([]byte("abcdefghjkmn"))
	salted := append(append([]byte{}, salt...), mac.Sum(nil)...)
	bare := identity.HashRecoveryCode(code)
	for name, stored := range map[string][]byte{"salted HMAC-SHA-256": salted, "bare SHA-256": bare[:]} {
		if !identity.RecoveryCodeMatches(stored, "ABCD EFGH JKMN") {
			t.Errorf("a %s code kept before argon2id no longer verifies", name)
		}
		if identity.RecoveryCodeMatches(stored, "abcd-efgh-jkmm") {
			t.Errorf("a %s code verifies another code", name)
		}
	}
}
