// Package pat issues and checks personal access tokens shaped <prefix>_<base62 secret>_<crc32>,
// a shape secret scanners can match; only the SHA-256 of a token is ever stored.
package pat

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"hash/crc32"
	"math/big"
	"regexp"
	"strings"
	"time"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
)

const alphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

var prefixShape = regexp.MustCompile(`^[a-z][a-z0-9]{1,15}$`)

func base62(b []byte, width int) string {
	n := new(big.Int).SetBytes(b)
	out := make([]byte, width)
	base := big.NewInt(62)
	mod := new(big.Int)
	for i := width - 1; i >= 0; i-- {
		n.DivMod(n, base, mod)
		out[i] = alphabet[mod.Int64()]
	}
	return string(out)
}

func checksum(body string) string {
	var b [4]byte
	c := crc32.ChecksumIEEE([]byte(body))
	b[0], b[1], b[2], b[3] = byte(c>>24), byte(c>>16), byte(c>>8), byte(c)
	return base62(b[:], 6)
}

// New makes a token with prefix, lowercase letters and digits starting with a letter, and returns
// it with the hash to store; the token itself is shown once and kept nowhere.
func New(prefix string) (token string, hash [32]byte, err error) {
	if !prefixShape.MatchString(prefix) {
		return "", hash, errors.New("pat: the prefix must be 2-16 lowercase letters or digits, starting with a letter")
	}
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return "", hash, err
	}
	body := prefix + "_" + base62(secret[:], 43)
	token = body + "_" + checksum(body)
	return token, Hash(token), nil
}

// Hash is what a Store looks a token up by.
func Hash(token string) [32]byte { return sha256.Sum256([]byte(token)) }

// Valid reports whether token has prefix and an intact checksum, without asking any store.
func Valid(prefix, token string) bool {
	body, sum, ok := strings.Cut(strings.TrimPrefix(token, prefix+"_"), "_")
	if !ok || !strings.HasPrefix(token, prefix+"_") || len(body) != 43 || len(sum) != 6 {
		return false
	}
	for _, c := range body {
		if !strings.ContainsRune(alphabet, c) {
			return false
		}
	}
	return checksum(prefix+"_"+body) == sum
}

// Grant is what a stored token stands for; Scopes are the permissions it may use, and an
// Expires of zero means it does not expire.
type Grant struct {
	Principal kernel.Principal
	Scopes    []string
	Expires   time.Time
}

// ErrUnknown is what a Store returns for a hash it does not hold, revoked tokens included.
var ErrUnknown = errors.New("pat: no such token")

// Store holds token hashes. Used is called after each accepted call so the app can keep last_used;
// its error is ignored.
type Store interface {
	Lookup(ctx context.Context, hash [32]byte) (Grant, error)
	Used(ctx context.Context, hash [32]byte, at time.Time)
}

// Authenticator accepts "Authorization: Bearer <Prefix>_..." and leaves any other credential to
// the next authenticator in a kernel.Chain.
type Authenticator struct {
	Prefix string
	Store  Store
	now    func() time.Time
}

// ScopesFrom is the scopes of the token the call came with, and false when it came with none.
func ScopesFrom(ctx context.Context) ([]string, bool) {
	return kernel.AbilitiesFrom(ctx)
}

func (a Authenticator) Authenticate(ctx context.Context, call kernel.Call) (context.Context, error) {
	raw, ok := strings.CutPrefix(call.Header.Get("Authorization"), "Bearer ")
	if !ok || !strings.HasPrefix(raw, a.Prefix+"_") {
		return nil, kernel.ErrNotMine
	}
	if !Valid(a.Prefix, raw) {
		return nil, fault.New(fault.CodeUnauthenticated, "the access token is malformed")
	}
	h := Hash(raw)
	g, err := a.Store.Lookup(ctx, h)
	if errors.Is(err, ErrUnknown) {
		return nil, fault.New(fault.CodeUnauthenticated, "the access token is unknown or revoked")
	}
	if err != nil {
		return nil, fault.Wrap(fault.CodeUnavailable, err)
	}
	now := time.Now
	if a.now != nil {
		now = a.now
	}
	at := now()
	if !g.Expires.IsZero() && !at.Before(g.Expires) {
		return nil, fault.New(fault.CodeUnauthenticated, "the access token has expired")
	}
	a.Store.Used(ctx, h, at)
	ctx = kernel.WithPrincipal(ctx, g.Principal)
	return kernel.WithAbilities(ctx, g.Scopes), nil
}
