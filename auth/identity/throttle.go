package identity

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/tradalab/scorix/auth/identity/password"
	"github.com/tradalab/scorix/observe"
)

const (
	accountPrefix  = "account:"
	ipPrefix       = "ip:"
	freeFailures   = 5
	firstDelay     = time.Second
	maxDelay       = 15 * time.Minute
	ipCeiling      = 100
	ipWindow       = time.Hour
	maxDelayShifts = 10
)

// AccountKey is the throttle key of sign-ins to login.
func AccountKey(login string) string { return accountPrefix + login }

// IPKey is the throttle key of sign-ins from the client address ip; every IPv6 address of one
// /64 shares a key, as one host can take them all.
func IPKey(ip string) string {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return ipPrefix + ip
	}
	if a = a.Unmap(); a.Is6() {
		p, _ := a.WithZone("").Prefix(64)
		return ipPrefix + p.String()
	}
	return ipPrefix + a.String()
}

// Throttler slows sign-in guessing without ever locking an account. An AccountKey waits after 5
// failures, twice as long after each further one up to 15 minutes; an IPKey waits once it has
// 100 failures within an hour. Success clears an AccountKey only.
type Throttler struct {
	Creds CredentialStore
	Now   func() time.Time
}

func (t *Throttler) now() time.Time {
	if t.Now != nil {
		return t.Now()
	}
	return time.Now()
}

// ThrottleRetention is how long a throttle key is kept after its last failure; by then it slows
// no one, since an account waits at most 15 minutes and an address counts one hour.
const ThrottleRetention = 24 * time.Hour

// ThrottleSweeper is a CredentialStore that deletes the throttle keys whose last failure is
// before olderThan, and says how many it deleted.
type ThrottleSweeper interface {
	Sweep(ctx context.Context, olderThan time.Time) (int, error)
}

// Allow is how long key must wait before its next attempt; 0 means try now.
func (t *Throttler) Allow(ctx context.Context, key string) (time.Duration, error) {
	th, err := t.Creds.Throttle(ctx, key)
	if err != nil {
		return 0, err
	}
	now := t.now()
	var until time.Time
	if strings.HasPrefix(key, ipPrefix) {
		if th.Fails < ipCeiling {
			return 0, nil
		}
		until = th.First.Add(ipWindow)
	} else {
		if th.Fails < freeFailures {
			return 0, nil
		}
		until = th.Last.Add(accountDelay(th.Fails))
	}
	if wait := until.Sub(now); wait > 0 {
		scope := "account"
		if strings.HasPrefix(key, ipPrefix) {
			scope = "ip"
		}
		observe.Count(ctx, MetricThrottleHits, observe.Label{Key: "scope", Value: scope})
		return wait, nil
	}
	return 0, nil
}

func accountDelay(fails int) time.Duration {
	shifts := fails - freeFailures
	if shifts >= maxDelayShifts {
		return maxDelay
	}
	return min(firstDelay<<shifts, maxDelay)
}

// Fail records a failed attempt on key.
func (t *Throttler) Fail(ctx context.Context, key string) error {
	now := t.now()
	if strings.HasPrefix(key, ipPrefix) {
		th, err := t.Creds.Throttle(ctx, key)
		if err != nil {
			return err
		}
		if th.Fails > 0 && !now.Before(th.First.Add(ipWindow)) {
			if err := t.Creds.Clear(ctx, key); err != nil {
				return err
			}
		}
	}
	return t.Creds.Fail(ctx, key, now)
}

var attempts keyLocks

type keyLocks struct {
	mu   sync.Mutex
	held map[string]*keyLock
}

type keyLock struct {
	mu   sync.Mutex
	refs int
}

// ThrottleHolder is a CredentialStore that lets one attempt on a key run at a time across every
// process sharing it, such as replicas on one Postgres; release must be called once.
type ThrottleHolder interface {
	HoldThrottle(ctx context.Context, key string) (release func(), err error)
}

// Hold lets one attempt on key run at a time in this process, and across processes when Creds
// is a ThrottleHolder, so concurrent guesses cannot all pass Allow before any Fail lands; call
// release once the attempt is settled.
func (t *Throttler) Hold(ctx context.Context, key string) (release func(), err error) {
	local := holdHere(key)
	h, ok := t.Creds.(ThrottleHolder)
	if !ok {
		return local, nil
	}
	shared, err := h.HoldThrottle(ctx, key)
	if err != nil {
		local()
		return nil, err
	}
	return sync.OnceFunc(func() {
		shared()
		local()
	}), nil
}

func holdHere(key string) (release func()) {
	attempts.mu.Lock()
	if attempts.held == nil {
		attempts.held = map[string]*keyLock{}
	}
	l := attempts.held[key]
	if l == nil {
		l = &keyLock{}
		attempts.held[key] = l
	}
	l.refs++
	attempts.mu.Unlock()
	l.mu.Lock()
	return sync.OnceFunc(func() {
		l.mu.Unlock()
		attempts.mu.Lock()
		if l.refs--; l.refs == 0 {
			delete(attempts.held, key)
		}
		attempts.mu.Unlock()
	})
}

// Succeed records a successful sign-in on key: an AccountKey starts over, an IPKey keeps its count.
func (t *Throttler) Succeed(ctx context.Context, key string) error {
	if strings.HasPrefix(key, ipPrefix) {
		return nil
	}
	return t.Creds.Clear(ctx, key)
}

// ErrSignInFailed is the one answer Authenticate gives for an unknown login, a wrong password,
// a user without a password, a service account, and a disabled user.
var ErrSignInFailed = errors.New("identity: the login or password is wrong")

var dummyHash = sync.OnceValues(func() (string, error) { return password.Hash("scorix: no such user") })

// Authenticate checks login and pw against users and creds and returns the user, or
// ErrSignInFailed in about the same time whatever the reason. A correct password stored under
// old parameters or as bcrypt is re-hashed and stored when creds is a PasswordRehasher.
func Authenticate(ctx context.Context, users UserStore, creds CredentialStore, login, pw string) (User, error) {
	u, err := users.ByLogin(ctx, login)
	switch {
	case errors.Is(err, ErrNoUser):
		return User{}, refuse(pw)
	case err != nil:
		return User{}, err
	}
	phc, err := creds.Password(ctx, u.ID)
	switch {
	case errors.Is(err, ErrNoPassword):
		return User{}, refuse(pw)
	case err != nil:
		return User{}, err
	}
	ok, rehash, err := password.Verify(phc, pw)
	if err != nil {
		return User{}, fmt.Errorf("identity: the stored password of user %s: %w", u.ID, err)
	}
	if !ok || u.Disabled || u.Kind == Service {
		return User{}, ErrSignInFailed
	}
	if rehash {
		if err := upgrade(ctx, creds, u.ID, phc, pw); err != nil {
			observe.Log(ctx).Warn("identity: re-hash password", "user", u.ID, "err", err)
		}
	}
	return u, nil
}

func refuse(pw string) error {
	if phc, err := dummyHash(); err == nil {
		_, _, _ = password.Verify(phc, pw)
	}
	return ErrSignInFailed
}

func upgrade(ctx context.Context, creds CredentialStore, userID, old, pw string) error {
	r, ok := creds.(PasswordRehasher)
	if !ok {
		return nil
	}
	phc, err := password.Hash(pw)
	if err != nil {
		return err
	}
	_, err = r.RehashPassword(ctx, userID, old, phc)
	return err
}
