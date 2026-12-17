// Package totp is RFC 6238 time-based one-time passwords as authenticator apps read them:
// HMAC-SHA1, 6 digits, a 30 second step and a 20 byte secret.
package totp

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"errors"
	"strings"
	"time"
)

const (
	Digits     = 6
	Period     = 30 * time.Second
	SecretSize = 20
	Skew       = 1
)

var encoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// NewSecret is a SecretSize byte secret from crypto/rand.
func NewSecret() ([]byte, error) {
	b := make([]byte, SecretSize)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	return b, nil
}

// Encode is secret in base32 without padding, as an authenticator app takes it.
func Encode(secret []byte) string { return encoding.EncodeToString(secret) }

// Decode reads a base32 secret, with or without padding, in either case.
func Decode(s string) ([]byte, error) {
	s = strings.TrimRight(strings.ToUpper(strings.ReplaceAll(s, " ", "")), "=")
	b, err := encoding.DecodeString(s)
	if err != nil {
		return nil, errors.New("totp: the secret is not base32")
	}
	return b, nil
}

// HOTP is the RFC 4226 code of secret at counter, digits long with leading zeros.
func HOTP(secret []byte, counter uint64, digits int) string {
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], counter)
	h := hmac.New(sha1.New, secret)
	_, _ = h.Write(msg[:])
	sum := h.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	bin := binary.BigEndian.Uint32(sum[off:off+4]) & 0x7fffffff
	mod := uint32(1)
	for range digits {
		mod *= 10
	}
	out := make([]byte, digits)
	v := bin % mod
	for i := digits - 1; i >= 0; i-- {
		out[i] = byte('0' + v%10)
		v /= 10
	}
	return string(out)
}

// Step is the time step t falls in, counted in Periods from the Unix epoch; -1 before it.
func Step(t time.Time) int64 {
	u := t.Unix()
	if u < 0 {
		return -1
	}
	return u / int64(Period/time.Second)
}

// Code is the Digits long code of secret at t.
func Code(secret []byte, t time.Time) string {
	s := Step(t)
	if s < 0 {
		return ""
	}
	return HOTP(secret, uint64(s), Digits)
}

// Verify finds the step within Skew of now whose code is code, and returns it so the caller
// stores it as the new lastStep. A step at or before lastStep is refused, so a code works once.
func Verify(secret []byte, code string, now time.Time, lastStep int64) (int64, bool) {
	code = strings.ReplaceAll(code, " ", "")
	if len(code) != Digits {
		return 0, false
	}
	for _, c := range []byte(code) {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	cur := Step(now)
	if cur < 0 {
		return 0, false
	}
	for step := cur - Skew; step <= cur+Skew; step++ {
		if step < 0 || step <= lastStep {
			continue
		}
		if subtle.ConstantTimeCompare([]byte(HOTP(secret, uint64(step), Digits)), []byte(code)) == 1 {
			return step, true
		}
	}
	return 0, false
}

// URI is the otpauth:// key URI an authenticator app scans for login at issuer. Neither may be
// empty or hold a colon, which the label uses to part them.
func URI(issuer, login string, secret []byte) (string, error) {
	if issuer == "" || login == "" || strings.Contains(issuer, ":") || strings.Contains(login, ":") {
		return "", errors.New("totp: the issuer and login must be non-empty and hold no colon")
	}
	return "otpauth://totp/" + escape(issuer) + ":" + escape(login) +
		"?secret=" + Encode(secret) + "&issuer=" + escape(issuer), nil
}

func escape(s string) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	for _, c := range []byte(s) {
		if 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || c == '-' || c == '.' || c == '_' || c == '~' {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hex[c>>4])
		b.WriteByte(hex[c&0x0f])
	}
	return b.String()
}
