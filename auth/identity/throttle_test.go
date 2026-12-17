package identity_test

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/memory"
	"github.com/tradalab/scorix/auth/identity/password"
)

type fakeClock struct{ now time.Time }

func (c *fakeClock) Now() time.Time { return c.now }

var start = time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)

func TestFailuresSlowDownWithoutLockingTheAccount(t *testing.T) {
	ctx := context.Background()
	c := &fakeClock{now: start}
	th := &identity.Throttler{Creds: memory.NewUsers(), Now: c.Now}
	key := identity.AccountKey("ana")
	var waits []time.Duration
	for range 16 {
		wait, err := th.Allow(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		c.now = c.now.Add(wait)
		if err := th.Fail(ctx, key); err != nil {
			t.Fatal(err)
		}
		next, _ := th.Allow(ctx, key)
		waits = append(waits, next)
	}
	want := []time.Duration{0, 0, 0, 0, time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second}
	for i, w := range want {
		if waits[i] != w {
			t.Fatalf("wait after failure %d = %v, want %v (all: %v)", i+1, waits[i], w, waits)
		}
	}
	if last := waits[len(waits)-1]; last != 15*time.Minute {
		t.Fatalf("wait after 16 failures = %v, want the 15 minute cap", last)
	}
	c.now = c.now.Add(15 * time.Minute)
	if wait, _ := th.Allow(ctx, key); wait != 0 {
		t.Fatalf("after the wait the account still waits %v: it must never lock", wait)
	}
	if err := th.Succeed(ctx, key); err != nil {
		t.Fatal(err)
	}
	if err := th.Fail(ctx, key); err != nil {
		t.Fatal(err)
	}
	if wait, _ := th.Allow(ctx, key); wait != 0 {
		t.Fatalf("a success did not clear the count: wait %v", wait)
	}
}

func TestAnAddressWaitsAfterAHundredFailuresInAnHour(t *testing.T) {
	ctx := context.Background()
	c := &fakeClock{now: start}
	th := &identity.Throttler{Creds: memory.NewUsers(), Now: c.Now}
	key := identity.IPKey("203.0.113.7")
	for i := range 100 {
		if wait, _ := th.Allow(ctx, key); wait != 0 {
			t.Fatalf("failure %d waits %v, want none under 100", i+1, wait)
		}
		_ = th.Fail(ctx, key)
		c.now = c.now.Add(time.Second)
	}
	wait, _ := th.Allow(ctx, key)
	if want := time.Hour - 100*time.Second; wait != want {
		t.Fatalf("wait after 100 failures = %v, want %v", wait, want)
	}
	_ = th.Succeed(ctx, key)
	if again, _ := th.Allow(ctx, key); again != wait {
		t.Fatalf("a success from the address cleared its ceiling: wait %v", again)
	}
	c.now = c.now.Add(wait)
	_ = th.Fail(ctx, key)
	if wait, _ := th.Allow(ctx, key); wait != 0 {
		t.Fatalf("a new hour still waits %v", wait)
	}
}

func setup(t *testing.T, login, pw string, edit func(*identity.User)) *memory.Users {
	t.Helper()
	s := memory.NewUsers()
	u := identity.User{ID: "id-" + login, Login: login, Kind: identity.Person, Source: "local", Stamp: "s1"}
	if edit != nil {
		edit(&u)
	}
	if err := s.Create(context.Background(), u); err != nil {
		t.Fatal(err)
	}
	if pw != "" {
		phc, err := password.Hash(pw)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.SetPassword(context.Background(), u.ID, phc); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func TestUnknownUserAndWrongPasswordLookTheSame(t *testing.T) {
	ctx := context.Background()
	s := setup(t, "ana", "a long passphrase", nil)
	_ = s.Create(ctx, identity.User{ID: "id-off", Login: "off", Stamp: "s"})
	off, _ := password.Hash("off passphrase")
	_ = s.SetPassword(ctx, "id-off", off)
	u, _ := s.Get(ctx, "id-off")
	u.Disabled = true
	_ = s.Update(ctx, u)
	_ = s.Create(ctx, identity.User{ID: "id-sso", Login: "sso", Stamp: "s"})

	cases := map[string][2]string{
		"unknown":     {"nobody", "a long passphrase"},
		"wrong":       {"ana", "another passphrase"},
		"disabled":    {"off", "off passphrase"},
		"no password": {"sso", "anything at all"},
	}
	times := map[string]time.Duration{}
	for name, c := range cases {
		begin := time.Now()
		_, err := identity.Authenticate(ctx, s, s, c[0], c[1])
		times[name] = time.Since(begin)
		if !errors.Is(err, identity.ErrSignInFailed) || err.Error() != identity.ErrSignInFailed.Error() {
			t.Errorf("%s: err = %v, want exactly ErrSignInFailed", name, err)
		}
	}
	if times["unknown"] < times["wrong"]/4 {
		t.Errorf("an unknown login answers in %v, a wrong password in %v: the dummy hash did not run", times["unknown"], times["wrong"])
	}
	if got, err := identity.Authenticate(ctx, s, s, "ana", "a long passphrase"); err != nil || got.ID != "id-ana" {
		t.Fatalf("right password = %q %v", got.ID, err)
	}
}

func TestASuccessfulSignInUpgradesAnOldHash(t *testing.T) {
	ctx := context.Background()
	s := setup(t, "ana", "", nil)
	old, err := bcrypt.GenerateFromPassword([]byte("htpasswd passphrase"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	_ = s.SetPassword(ctx, "id-ana", string(old))
	if _, err := identity.Authenticate(ctx, s, s, "ana", "wrong passphrase"); !errors.Is(err, identity.ErrSignInFailed) {
		t.Fatalf("wrong = %v", err)
	}
	if phc, _ := s.Password(ctx, "id-ana"); phc != string(old) {
		t.Fatal("a failed sign-in replaced the hash")
	}
	if _, err := identity.Authenticate(ctx, s, s, "ana", "htpasswd passphrase"); err != nil {
		t.Fatal(err)
	}
	phc, _ := s.Password(ctx, "id-ana")
	if !strings.HasPrefix(phc, "$argon2id$v=19$m=19456,t=2,p=1$") {
		t.Fatalf("stored hash after sign-in = %q, want argon2id under the current params", phc)
	}
	if ok, rehash, err := password.Verify(phc, "htpasswd passphrase"); !ok || rehash || err != nil {
		t.Fatalf("upgraded hash: ok %v rehash %v err %v", ok, rehash, err)
	}
	if u, _ := s.Get(ctx, "id-ana"); u.Stamp != "s1" {
		t.Fatalf("re-hashing changed the stamp to %q and would end the user's sessions", u.Stamp)
	}
}

func TestOneIPv6Slash64SharesOneIPKey(t *testing.T) {
	if identity.IPKey("2001:db8:1:2::1") != identity.IPKey("2001:db8:1:2:ffff:ffff:ffff:ffff") {
		t.Fatal("two addresses of one /64 have different IP keys")
	}
	if identity.IPKey("2001:db8:1:2::1") == identity.IPKey("2001:db8:1:3::1") {
		t.Fatal("two /64s share an IP key")
	}
	if identity.IPKey("::ffff:203.0.113.7") != identity.IPKey("203.0.113.7") {
		t.Fatal("an IPv4-mapped address has another key than the IPv4 address")
	}
	if identity.IPKey("203.0.113.7") == identity.IPKey("203.0.113.8") {
		t.Fatal("two IPv4 addresses share an IP key")
	}
}

func TestMemoryThrottlesForgetKeysIdleForADay(t *testing.T) {
	ctx := context.Background()
	creds := memory.NewUsers()
	old := identity.AccountKey("guess-0")
	for i := range 5000 {
		if err := creds.Fail(ctx, identity.AccountKey("guess-"+strconv.Itoa(i)), start); err != nil {
			t.Fatal(err)
		}
	}
	if err := creds.Fail(ctx, identity.AccountKey("ana"), start.Add(25*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if th, _ := creds.Throttle(ctx, old); th.Fails != 0 {
		t.Fatalf("a key idle for a day still holds %d failures", th.Fails)
	}
	if th, _ := creds.Throttle(ctx, identity.AccountKey("ana")); th.Fails != 1 {
		t.Fatalf("the fresh key holds %d failures, want 1", th.Fails)
	}
}
