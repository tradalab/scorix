// Package password hashes passwords with argon2id, checks stored hashes including htpasswd
// bcrypt ones, and holds the length and common-password rules of OWASP ASVS 5.0 V6.2.
package password

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/bcrypt"
)

// Params are the argon2id costs of a hash: Memory in KiB, Time passes, Threads lanes, and the
// salt and tag lengths in bytes.
type Params struct {
	Memory  uint32
	Time    uint32
	Threads uint8
	SaltLen int
	KeyLen  int
}

// Current is what Hash uses: OWASP's argon2id minimum with RFC 9106's 128-bit salt and 256-bit tag.
var Current = Params{Memory: 19456, Time: 2, Threads: 1, SaltLen: 16, KeyLen: 32}

const (
	maxMemory     = 1 << 18
	maxTime       = 10
	maxThreads    = 16
	minSaltLen    = 8
	maxSaltLen    = 64
	minKeyLen     = 16
	maxKeyLen     = 64
	maxBcryptCost = 14
)

// ErrUnknownHash is what Verify returns for a stored hash that is neither argon2id nor bcrypt, or
// whose costs are out of the range it will compute.
var ErrUnknownHash = errors.New("password: the stored hash is not a usable argon2id or bcrypt hash")

var b64 = base64.RawStdEncoding

// Hash is pw as an argon2id PHC string under Current.
func Hash(pw string) (string, error) { return HashWith(Current, pw) }

// HashWith is pw as an argon2id PHC string under p, which Verify reads back; a secret with far
// more entropy than a password, such as a recovery code, may take lower costs than Current.
func HashWith(p Params, pw string) (string, error) {
	salt := make([]byte, p.SaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("password: salt: %w", err)
	}
	return encode(p, salt, derive(p, salt, pw)), nil
}

func derive(p Params, salt []byte, pw string) []byte {
	return argon2.IDKey([]byte(pw), salt, p.Time, p.Memory, p.Threads, uint32(p.KeyLen))
}

func encode(p Params, salt, key []byte) string {
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, p.Memory, p.Time, p.Threads, b64.EncodeToString(salt), b64.EncodeToString(key))
}

// Verify reports whether pw matches the stored phc, and whether the hash should be replaced by
// Hash(pw) because it is bcrypt or was made under other Params. Only a malformed phc is an error.
func Verify(phc, pw string) (ok, rehash bool, err error) {
	switch {
	case strings.HasPrefix(phc, "$2a$"), strings.HasPrefix(phc, "$2b$"), strings.HasPrefix(phc, "$2y$"):
		return verifyBcrypt(phc, pw)
	case strings.HasPrefix(phc, "$argon2id$"):
		return verifyArgon2id(phc, pw)
	}
	return false, false, ErrUnknownHash
}

func verifyBcrypt(phc, pw string) (bool, bool, error) {
	cost, err := bcrypt.Cost([]byte(phc))
	if err != nil || cost > maxBcryptCost {
		return false, false, ErrUnknownHash
	}
	err = bcrypt.CompareHashAndPassword([]byte(phc), []byte(pw))
	switch {
	case err == nil:
		return true, true, nil
	case errors.Is(err, bcrypt.ErrMismatchedHashAndPassword), errors.Is(err, bcrypt.ErrPasswordTooLong):
		return false, false, nil
	}
	return false, false, ErrUnknownHash
}

func verifyArgon2id(phc, pw string) (bool, bool, error) {
	p, salt, want, err := parse(phc)
	if err != nil {
		return false, false, err
	}
	got := derive(p, salt, pw)
	if subtle.ConstantTimeCompare(got, want) != 1 {
		return false, false, nil
	}
	return true, p != Current, nil
}

func parse(phc string) (Params, []byte, []byte, error) {
	f := strings.Split(phc, "$")
	if len(f) != 6 || f[0] != "" || f[1] != "argon2id" || f[2] != "v=19" {
		return Params{}, nil, nil, ErrUnknownHash
	}
	var p Params
	parts := strings.Split(f[3], ",")
	if len(parts) != 3 {
		return Params{}, nil, nil, ErrUnknownHash
	}
	m, okM := field(parts[0], "m=", 32)
	t, okT := field(parts[1], "t=", 32)
	l, okP := field(parts[2], "p=", 8)
	if !okM || !okT || !okP {
		return Params{}, nil, nil, ErrUnknownHash
	}
	p.Memory, p.Time, p.Threads = uint32(m), uint32(t), uint8(l)
	salt, err1 := b64.Strict().DecodeString(f[4])
	key, err2 := b64.Strict().DecodeString(f[5])
	p.SaltLen, p.KeyLen = len(salt), len(key)
	switch {
	case err1 != nil, err2 != nil,
		p.Threads < 1, p.Threads > maxThreads,
		p.Time < 1, p.Time > maxTime,
		p.Memory < 8*uint32(p.Threads), p.Memory > maxMemory,
		p.SaltLen < minSaltLen, p.SaltLen > maxSaltLen,
		p.KeyLen < minKeyLen, p.KeyLen > maxKeyLen:
		return Params{}, nil, nil, ErrUnknownHash
	}
	return p, salt, key, nil
}

func field(s, prefix string, bits int) (uint64, bool) {
	v, ok := strings.CutPrefix(s, prefix)
	if !ok || v == "" || v[0] == '+' || (len(v) > 1 && v[0] == '0') {
		return 0, false
	}
	n, err := strconv.ParseUint(v, 10, bits)
	return n, err == nil
}
