package identity

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/tradalab/scorix/auth/identity/password"
	"github.com/tradalab/scorix/auth/identity/totp"
)

// FactorTOTP is the Kind of an authenticator app factor.
const FactorTOTP = "totp"

// Factor is one second factor of a user. LastStep is the last TOTP step accepted, 0 for none.
type Factor struct {
	UserID   string
	Kind     string
	Secret   []byte
	LastStep int64
	Label    string
	Created  time.Time
}

// RecoveryCode is what a store keeps of one recovery code: an argon2id hash as SaltRecoveryCode
// makes it, or a salted HMAC or bare SHA-256 kept before. Used is zero until spent.
type RecoveryCode struct {
	Hash []byte
	Used time.Time
}

var (
	// ErrNoFactor is a user without a factor of the kind asked for.
	ErrNoFactor = errors.New("identity: the user has no such second factor")
	// ErrStepUsed is an AdvanceStep to a step at or before the stored one.
	ErrStepUsed = errors.New("identity: the one-time code was already used")
	// ErrNoRecoveryCode is a recovery code that is unknown or spent.
	ErrNoRecoveryCode = errors.New("identity: the recovery code is unknown or used")
	// ErrNoSeal is an enrolment refused because the store cannot seal the secret at rest.
	ErrNoSeal = errors.New("identity: no SCORIX_MASTER_KEY or keychain entry to seal the second factor secret with, so enrolment is refused")
	// ErrMFAFailed is the one answer CheckTOTP and UseRecoveryCode give for a wrong, reused or
	// missing code.
	ErrMFAFailed = errors.New("identity: the code is wrong")
)

// MFAStore keeps second factors and recovery codes. AdvanceStep raises LastStep atomically, else
// ErrStepUsed; SetRecoveryCodes replaces the codes, UseRecoveryCode spends one once; DeleteFactors
// drops factors and codes. WithTOTP names which of userIDs hold a FactorTOTP, in one read.
type MFAStore interface {
	PutFactor(ctx context.Context, f Factor) error
	Factor(ctx context.Context, userID, kind string) (Factor, error)
	Factors(ctx context.Context, userID string) ([]Factor, error)
	AdvanceStep(ctx context.Context, userID, kind string, step int64) error
	DeleteFactor(ctx context.Context, userID, kind string) error
	SetRecoveryCodes(ctx context.Context, userID string, hashes [][]byte) error
	RecoveryCodes(ctx context.Context, userID string) ([]RecoveryCode, error)
	UseRecoveryCode(ctx context.Context, userID string, hash []byte, at time.Time) error
	DeleteFactors(ctx context.Context, userID string) error
	WithTOTP(ctx context.Context, userIDs []string) (map[string]bool, error)
}

const mfaPrefix = "mfa:"

// MFAKey is the throttle key of second factor attempts by user id.
func MFAKey(userID string) string { return mfaPrefix + userID }

// ThrottledError is an attempt refused because its key must wait Wait first.
type ThrottledError struct{ Wait time.Duration }

func (e *ThrottledError) Error() string {
	return fmt.Sprintf("identity: too many attempts, wait %s", e.Wait.Round(time.Second))
}

// MFA checks second factor codes of users, throttled per user like sign-ins.
type MFA struct {
	Store    MFAStore
	Throttle *Throttler
	Now      func() time.Time
}

func (m *MFA) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func (m *MFA) admit(ctx context.Context, userID string) error {
	wait, err := m.Throttle.Allow(ctx, MFAKey(userID))
	if err != nil {
		return err
	}
	if wait > 0 {
		return &ThrottledError{Wait: wait}
	}
	return nil
}

func (m *MFA) settle(ctx context.Context, userID string, ok bool) error {
	if !ok {
		if err := m.Throttle.Fail(ctx, MFAKey(userID)); err != nil {
			return err
		}
		return ErrMFAFailed
	}
	return m.Throttle.Succeed(ctx, MFAKey(userID))
}

// CheckTOTP accepts code from userID's authenticator app once, or is ErrMFAFailed, or a
// *ThrottledError while the user must wait.
func (m *MFA) CheckTOTP(ctx context.Context, userID, code string) error {
	release, err := m.Throttle.Hold(ctx, MFAKey(userID))
	if err != nil {
		return err
	}
	defer release()
	if err := m.admit(ctx, userID); err != nil {
		return err
	}
	f, err := m.Store.Factor(ctx, userID, FactorTOTP)
	if errors.Is(err, ErrNoFactor) {
		return m.settle(ctx, userID, false)
	}
	if err != nil {
		return err
	}
	step, ok := totp.Verify(f.Secret, code, m.now(), f.LastStep)
	if ok {
		err := m.Store.AdvanceStep(ctx, userID, FactorTOTP, step)
		switch {
		case errors.Is(err, ErrStepUsed):
			ok = false
		case err != nil:
			return err
		}
	}
	return m.settle(ctx, userID, ok)
}

// UseRecoveryCode spends one of userID's recovery codes, or is ErrMFAFailed, or a
// *ThrottledError while the user must wait.
func (m *MFA) UseRecoveryCode(ctx context.Context, userID, code string) error {
	release, err := m.Throttle.Hold(ctx, MFAKey(userID))
	if err != nil {
		return err
	}
	defer release()
	if err := m.admit(ctx, userID); err != nil {
		return err
	}
	codes, err := m.Store.RecoveryCodes(ctx, userID)
	if err != nil {
		return err
	}
	var spent []byte
	for _, c := range codes {
		if RecoveryCodeMatches(c.Hash, code) && c.Used.IsZero() {
			spent = c.Hash
		}
	}
	ok := spent != nil
	if ok {
		err := m.Store.UseRecoveryCode(ctx, userID, spent, m.now())
		switch {
		case errors.Is(err, ErrNoRecoveryCode):
			ok = false
		case err != nil:
			return err
		}
	}
	return m.settle(ctx, userID, ok)
}

// EnrollTOTP makes a new authenticator app secret for user and returns it with the key URI to
// show as a QR code. Nothing is stored until ConfirmTOTP.
func EnrollTOTP(issuer string, u User) (secret []byte, uri string, err error) {
	if secret, err = totp.NewSecret(); err != nil {
		return nil, "", err
	}
	if uri, err = totp.URI(issuer, u.Login, secret); err != nil {
		return nil, "", err
	}
	return secret, uri, nil
}

// ConfirmTOTP stores secret as userID's authenticator app factor once code proves the app holds
// it; a wrong code is ErrMFAFailed and stores nothing.
func (m *MFA) ConfirmTOTP(ctx context.Context, userID string, secret []byte, code, label string) error {
	release, err := m.Throttle.Hold(ctx, MFAKey(userID))
	if err != nil {
		return err
	}
	defer release()
	if err := m.admit(ctx, userID); err != nil {
		return err
	}
	now := m.now()
	step, ok := totp.Verify(secret, code, now, 0)
	if ok {
		f := Factor{UserID: userID, Kind: FactorTOTP, Secret: secret, LastStep: step, Label: label, Created: now}
		if err := m.Store.PutFactor(ctx, f); err != nil {
			return err
		}
	}
	return m.settle(ctx, userID, ok)
}

// RecoveryCodeCount is how many recovery codes NewRecoveryCodes makes.
const RecoveryCodeCount = 10

const (
	recoveryAlphabet = "0123456789abcdefghjkmnpqrstvwxyz"
	recoveryChars    = 12
	recoveryGroup    = 4
)

// NewRecoveryCodes makes RecoveryCodeCount codes of 60 random bits each, shaped xxxx-xxxx-xxxx,
// and their salted hashes to store; the codes are shown once and kept nowhere.
func NewRecoveryCodes() (codes []string, hashes [][]byte, err error) {
	for range RecoveryCodeCount {
		var raw [recoveryChars]byte
		if _, err := rand.Read(raw[:]); err != nil {
			return nil, nil, err
		}
		var b strings.Builder
		for i, r := range raw {
			if i > 0 && i%recoveryGroup == 0 {
				b.WriteByte('-')
			}
			b.WriteByte(recoveryAlphabet[r&0x1f])
		}
		code := b.String()
		salted, err := SaltRecoveryCode(code)
		if err != nil {
			return nil, nil, err
		}
		codes = append(codes, code)
		hashes = append(hashes, salted)
	}
	return codes, hashes, nil
}

const recoverySalt = 16

var recoveryParams = password.Params{Memory: 4096, Time: 1, Threads: 1, SaltLen: 16, KeyLen: 32}

// SaltRecoveryCode is what a store keeps for code: an argon2id PHC string at a low cost, which
// 60 random bits of code allow (OWASP ASVS 5.0 6.5.2).
func SaltRecoveryCode(code string) ([]byte, error) {
	phc, err := password.HashWith(recoveryParams, normalRecoveryCode(code))
	if err != nil {
		return nil, err
	}
	return []byte(phc), nil
}

func saltedSum(salt []byte, code string) []byte {
	mac := hmac.New(sha256.New, salt)
	mac.Write([]byte(normalRecoveryCode(code)))
	return mac.Sum(nil)
}

// RecoveryCodeMatches reports whether stored, argon2id, a salted HMAC-SHA-256 or a bare
// HashRecoveryCode, is code's.
func RecoveryCodeMatches(stored []byte, code string) bool {
	if bytes.HasPrefix(stored, []byte("$argon2id$")) {
		ok, _, err := password.Verify(string(stored), normalRecoveryCode(code))
		return err == nil && ok
	}
	switch len(stored) {
	case recoverySalt + sha256.Size:
		return hmac.Equal(stored[recoverySalt:], saltedSum(stored[:recoverySalt], code))
	case sha256.Size:
		h := HashRecoveryCode(code)
		return subtle.ConstantTimeCompare(stored, h[:]) == 1
	}
	return false
}

// HashRecoveryCode is the bare SHA-256 a store kept for code before codes were salted. Case,
// dashes and spaces do not count, and i, l and o read as 1, 1 and 0.
func HashRecoveryCode(code string) [32]byte {
	return sha256.Sum256([]byte(normalRecoveryCode(code)))
}

func normalRecoveryCode(code string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(code) {
		switch r {
		case '-', ' ':
		case 'i', 'l':
			b.WriteByte('1')
		case 'o':
			b.WriteByte('0')
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}
