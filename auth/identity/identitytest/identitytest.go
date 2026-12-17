// Package identitytest is the behaviour every identity.SessionStore must show, run against a
// backend by its own tests.
package identitytest

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/kernel"
)

// Backend opens a store under test. New makes a fresh empty backing and returns a function that
// opens another handle on it, as a second server or a restart would. Durable says a handle
// opened later sees what an earlier one wrote; Dump returns everything the backing holds as text.
type Backend struct {
	New     func(t *testing.T) func() identity.SessionStore
	Durable bool
	Dump    func(t *testing.T, s identity.SessionStore) string
}

// Run runs the whole suite against b.
func Run(t *testing.T, b Backend) {
	tests := map[string]func(*testing.T, Backend){
		"TestAStoredSessionComesBackWhole":          testRoundTrip,
		"TestAnUnknownIDIsErrNoSession":             testUnknown,
		"TestTouchMovesSeenOnly":                    testTouch,
		"TestDeleteEndsOneSession":                  testDelete,
		"TestBySubjectListsOnlyThatPrincipal":       testBySubject,
		"TestEndSubjectEndsEverySessionOfOneUser":   testEndSubject,
		"TestEndOIDCSubjectEndsTheIssuersSessions":  testEndOIDCSubject,
		"TestSweepRemovesOnlyExpiredSessions":       testSweep,
		"TestASessionSurvivesARestart":              testRestart,
		"TestTheStoreNeverHoldsTheCookieSecret":     testNoSecret,
		"TestTwoServersOnOneStoreSeeTheSameSignOut": testTwoServers,
		"TestIdleAndAbsoluteLimitsHoldInTheStore":   testLimits,
		"TestAStaleStampEndsTheSession":             testStamp,
		"TestTouchIsWrittenAtMostOnceAMinute":       testTouchCoalesced,
		"TestAWatchedSessionReportsItsEnd":          testWatch,
	}
	names := make([]string, 0, len(tests))
	for name := range tests {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		t.Run(name, func(t *testing.T) { tests[name](t, b) })
	}
}

var (
	ana = kernel.Principal{Kind: kernel.User, ID: "ana"}
	bo  = kernel.Principal{Kind: kernel.User, ID: "bo"}
	t0  = time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
)

type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func sessions(store identity.SessionStore, c *clock) *identity.Sessions {
	return &identity.Sessions{Store: store, Idle: 8 * time.Hour, Absolute: 7 * 24 * time.Hour, Now: c.Now}
}

func id(n byte) [32]byte {
	var b [32]byte
	b[0], b[31] = n, n
	return b
}

func full(n byte, p kernel.Principal) identity.Session {
	return identity.Session{
		ID:        id(n),
		Principal: p,
		Info:      kernel.AuthInfo{Acr: "mfa", Amr: []string{"pwd", "otp"}, AuthTime: t0, Session: "h"},
		Groups:    []string{"admin", "ops"},
		Stamp:     "stamp-1",
		Subject:   "oidc-" + p.ID,
		IDToken:   "eyJ.token." + p.ID,
		IP:        "203.0.113.7",
		UserAgent: "Mozilla/5.0",
		Created:   t0,
		Seen:      t0.Add(time.Minute),
		Expires:   t0.Add(7 * 24 * time.Hour),
	}
}

func put(t *testing.T, s identity.SessionStore, sess identity.Session) {
	t.Helper()
	if err := s.Put(context.Background(), sess); err != nil {
		t.Fatal(err)
	}
}

func equal(t *testing.T, got, want identity.Session) {
	t.Helper()
	switch {
	case got.ID != want.ID, got.Principal != want.Principal, got.Stamp != want.Stamp, got.Subject != want.Subject,
		got.IDToken != want.IDToken, got.IP != want.IP, got.UserAgent != want.UserAgent:
		t.Errorf("session = %+v, want %+v", got, want)
	case !got.Created.Equal(want.Created), !got.Seen.Equal(want.Seen), !got.Expires.Equal(want.Expires):
		t.Errorf("times = %v %v %v, want %v %v %v", got.Created, got.Seen, got.Expires, want.Created, want.Seen, want.Expires)
	case !slices.Equal(got.Groups, want.Groups):
		t.Errorf("groups = %v, want %v", got.Groups, want.Groups)
	case got.Info.Acr != want.Info.Acr, !slices.Equal(got.Info.Amr, want.Info.Amr), !got.Info.AuthTime.Equal(want.Info.AuthTime), got.Info.Session != want.Info.Session:
		t.Errorf("info = %+v, want %+v", got.Info, want.Info)
	}
}

func gone(t *testing.T, s identity.SessionStore, ids ...[32]byte) {
	t.Helper()
	for _, i := range ids {
		if _, err := s.Get(context.Background(), i); !errors.Is(err, identity.ErrNoSession) {
			t.Errorf("session %x: err = %v, want ErrNoSession", i[:2], err)
		}
	}
}

func there(t *testing.T, s identity.SessionStore, ids ...[32]byte) {
	t.Helper()
	for _, i := range ids {
		if _, err := s.Get(context.Background(), i); err != nil {
			t.Errorf("session %x: %v", i[:2], err)
		}
	}
}

func testRoundTrip(t *testing.T, b Backend) {
	s := b.New(t)()
	want := full(1, ana)
	put(t, s, want)
	got, err := s.Get(context.Background(), want.ID)
	if err != nil {
		t.Fatal(err)
	}
	equal(t, got, want)
	want.Stamp, want.Groups = "stamp-2", nil
	put(t, s, want)
	got, err = s.Get(context.Background(), want.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Stamp != "stamp-2" || len(got.Groups) != 0 {
		t.Errorf("a second Put did not replace the session: %+v", got)
	}
}

func testUnknown(t *testing.T, b Backend) {
	s := b.New(t)()
	gone(t, s, id(9))
	if err := s.Delete(context.Background(), id(9)); err != nil {
		t.Errorf("Delete of an unknown id = %v, want nil", err)
	}
}

func testTouch(t *testing.T, b Backend) {
	s := b.New(t)()
	want := full(1, ana)
	put(t, s, want)
	later := t0.Add(time.Hour)
	if err := s.Touch(context.Background(), want.ID, later); err != nil {
		t.Fatal(err)
	}
	got, err := s.Get(context.Background(), want.ID)
	if err != nil {
		t.Fatal(err)
	}
	want.Seen = later
	equal(t, got, want)
	if err := s.Touch(context.Background(), id(9), later); !errors.Is(err, identity.ErrNoSession) {
		t.Errorf("Touch of an unknown id = %v, want ErrNoSession", err)
	}
}

func testDelete(t *testing.T, b Backend) {
	s := b.New(t)()
	put(t, s, full(1, ana))
	put(t, s, full(2, ana))
	if err := s.Delete(context.Background(), id(1)); err != nil {
		t.Fatal(err)
	}
	gone(t, s, id(1))
	there(t, s, id(2))
}

func testBySubject(t *testing.T, b Backend) {
	s := b.New(t)()
	put(t, s, full(1, ana))
	put(t, s, full(2, bo))
	put(t, s, full(3, ana))
	put(t, s, full(4, kernel.Principal{Kind: kernel.Service, ID: "ana"}))
	list, err := s.BySubject(context.Background(), ana)
	if err != nil {
		t.Fatal(err)
	}
	var got [][32]byte
	for _, sess := range list {
		got = append(got, sess.ID)
	}
	if len(got) != 2 || !slices.Contains(got, id(1)) || !slices.Contains(got, id(3)) {
		t.Errorf("BySubject(ana) = %d sessions, want sessions 1 and 3", len(got))
	}
	none, err := s.BySubject(context.Background(), kernel.Principal{Kind: kernel.User, ID: "nobody"})
	if err != nil || len(none) != 0 {
		t.Errorf("BySubject(nobody) = %v, %v", none, err)
	}
}

func testEndSubject(t *testing.T, b Backend) {
	s := b.New(t)()
	put(t, s, full(1, ana))
	put(t, s, full(2, ana))
	put(t, s, full(3, bo))
	n, err := sessions(s, &clock{now: t0}).EndSubject(context.Background(), ana)
	if err != nil || n != 2 {
		t.Fatalf("EndSubject = %d, %v, want 2", n, err)
	}
	gone(t, s, id(1), id(2))
	there(t, s, id(3))
}

func testEndOIDCSubject(t *testing.T, b Backend) {
	s := b.New(t)()
	a1, a2, other, local := full(1, ana), full(2, ana), full(3, bo), full(4, bo)
	local.Subject = ""
	for _, sess := range []identity.Session{a1, a2, other, local} {
		put(t, s, sess)
	}
	ss := sessions(s, &clock{now: t0})
	if n, err := ss.EndOIDCSubject(context.Background(), ""); err != nil || n != 0 {
		t.Fatalf("EndOIDCSubject(\"\") = %d, %v; an empty subject must end nothing", n, err)
	}
	n, err := ss.EndOIDCSubject(context.Background(), "oidc-ana")
	if err != nil || n != 2 {
		t.Fatalf("EndOIDCSubject = %d, %v, want 2", n, err)
	}
	gone(t, s, id(1), id(2))
	there(t, s, id(3), id(4))
	if n, err := s.DeleteByOIDCSubject(context.Background(), ""); err != nil || n != 0 {
		t.Errorf("store DeleteByOIDCSubject(\"\") = %d, %v; sessions with no subject must stay", n, err)
	}
	there(t, s, id(4))
}

func testSweep(t *testing.T, b Backend) {
	s := b.New(t)()
	old, live := full(1, ana), full(2, ana)
	old.Expires = t0.Add(time.Hour)
	live.Expires = t0.Add(3 * time.Hour)
	put(t, s, old)
	put(t, s, live)
	c := &clock{now: t0.Add(2 * time.Hour)}
	n, err := sessions(s, c).Sweep(context.Background())
	if err != nil || n != 1 {
		t.Fatalf("Sweep = %d, %v, want 1", n, err)
	}
	gone(t, s, id(1))
	there(t, s, id(2))
}

func testRestart(t *testing.T, b Backend) {
	if !b.Durable {
		t.Skip("this backend keeps sessions only while the process runs")
	}
	open := b.New(t)
	c := &clock{now: t0}
	secret, err := sessions(open(), c).Start(context.Background(), identity.Session{Principal: ana, Groups: []string{"ops"}, IDToken: "eyJ.restart"})
	if err != nil {
		t.Fatal(err)
	}
	c.Add(time.Hour)
	got, err := sessions(open(), c).Get(context.Background(), secret)
	if err != nil {
		t.Fatalf("after a restart the session is gone: %v", err)
	}
	if got.Principal != ana || !slices.Equal(got.Groups, []string{"ops"}) || got.IDToken != "eyJ.restart" {
		t.Errorf("after a restart the session is %+v", got)
	}
}

func testNoSecret(t *testing.T, b Backend) {
	s := b.New(t)()
	secret, err := sessions(s, &clock{now: t0}).Start(context.Background(), identity.Session{Principal: ana})
	if err != nil {
		t.Fatal(err)
	}
	if b.Dump != nil {
		if dump := b.Dump(t, s); strings.Contains(dump, secret) {
			t.Fatal("the store holds the cookie secret")
		}
	}
	list, err := s.BySubject(context.Background(), ana)
	if err != nil || len(list) != 1 {
		t.Fatalf("BySubject = %v, %v", list, err)
	}
	if list[0].ID != identity.IDOf(secret) {
		t.Error("the stored id is not the SHA-256 of the secret")
	}
	if strings.Contains(list[0].Info.Session, secret) || strings.Contains(list[0].Handle(), secret) {
		t.Error("the session handle carries the secret")
	}
}

func testTwoServers(t *testing.T, b Backend) {
	open := b.New(t)
	c := &clock{now: t0}
	one, two := sessions(open(), c), sessions(open(), c)
	secret, err := one.Start(context.Background(), identity.Session{Principal: ana})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := two.Get(context.Background(), secret); err != nil {
		t.Fatalf("the second server does not see the sign-in: %v", err)
	}
	if err := one.Drop(context.Background(), secret); err != nil {
		t.Fatal(err)
	}
	if _, err := two.Get(context.Background(), secret); !errors.Is(err, identity.ErrNoSession) {
		t.Fatalf("the second server still takes a signed-out session: %v", err)
	}
	other, err := two.Start(context.Background(), identity.Session{Principal: bo})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := one.EndSubject(context.Background(), bo); err != nil {
		t.Fatal(err)
	}
	if _, err := two.Get(context.Background(), other); !errors.Is(err, identity.ErrNoSession) {
		t.Fatalf("the second server still takes a session ended for the user: %v", err)
	}
}

func testLimits(t *testing.T, b Backend) {
	open := b.New(t)
	c := &clock{now: t0}
	ss := sessions(open(), c)
	ctx := context.Background()

	idle, err := ss.Start(ctx, identity.Session{Principal: ana})
	if err != nil {
		t.Fatal(err)
	}
	c.Add(7 * time.Hour)
	if _, err := sessions(open(), c).Get(ctx, idle); err != nil {
		t.Fatalf("a session used within Idle ended: %v", err)
	}
	c.Add(8*time.Hour + time.Second)
	if _, err := sessions(open(), c).Get(ctx, idle); !errors.Is(err, identity.ErrNoSession) {
		t.Fatalf("a session idle past Idle is still live: %v", err)
	}
	gone(t, open(), identity.IDOf(idle))

	busy, err := ss.Start(ctx, identity.Session{Principal: ana})
	if err != nil {
		t.Fatal(err)
	}
	for range 7 * 24 / 4 {
		c.Add(4 * time.Hour)
		if _, err := sessions(open(), c).Get(ctx, busy); err != nil {
			t.Fatalf("a session in use ended %v after sign-in, within Absolute: %v", c.Now().Sub(t0), err)
		}
	}
	c.Add(time.Second)
	if _, err := sessions(open(), c).Get(ctx, busy); !errors.Is(err, identity.ErrNoSession) {
		t.Fatalf("a session in use past Absolute is still live: %v", err)
	}
	list, err := ss.Of(ctx, ana)
	if err != nil || len(list) != 0 {
		t.Errorf("Of lists %d ended sessions, %v", len(list), err)
	}
}

type stamps struct {
	mu sync.Mutex
	by map[kernel.Principal]string
}

func (s *stamps) Stamp(_ context.Context, p kernel.Principal) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.by[p], nil
}

func (s *stamps) set(p kernel.Principal, v string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.by[p] = v
}

func testStamp(t *testing.T, b Backend) {
	open := b.New(t)
	st := &stamps{by: map[kernel.Principal]string{ana: "s1", bo: "s1"}}
	c := &clock{now: t0}
	ss := sessions(open(), c)
	ss.Stamps = st
	ctx := context.Background()
	a, err := ss.Start(ctx, identity.Session{Principal: ana})
	if err != nil {
		t.Fatal(err)
	}
	other, err := ss.Start(ctx, identity.Session{Principal: bo})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := ss.Get(ctx, a); err != nil || got.Stamp != "s1" {
		t.Fatalf("Get = %+v, %v; want the stamp from sign-in", got, err)
	}
	st.set(ana, "s2")
	if _, err := ss.Get(ctx, a); !errors.Is(err, identity.ErrNoSession) {
		t.Fatalf("a session under a stale stamp is still live: %v", err)
	}
	gone(t, open(), identity.IDOf(a))
	if _, err := ss.Get(ctx, other); err != nil {
		t.Fatalf("another user's session ended with the stamp change: %v", err)
	}
	unchecked := sessions(open(), c)
	if _, err := unchecked.Get(ctx, other); err != nil {
		t.Fatalf("Sessions without Stamps refused a session: %v", err)
	}
}

type countingStore struct {
	identity.SessionStore
	mu      sync.Mutex
	touches int
}

func (c *countingStore) Touch(ctx context.Context, id [32]byte, seen time.Time) error {
	c.mu.Lock()
	c.touches++
	c.mu.Unlock()
	return c.SessionStore.Touch(ctx, id, seen)
}

func testTouchCoalesced(t *testing.T, b Backend) {
	store := &countingStore{SessionStore: b.New(t)()}
	c := &clock{now: t0}
	ss := sessions(store, c)
	ctx := context.Background()
	secret, err := ss.Start(ctx, identity.Session{Principal: ana})
	if err != nil {
		t.Fatal(err)
	}
	for range 10 {
		c.Add(5 * time.Second)
		if _, err := ss.Get(ctx, secret); err != nil {
			t.Fatal(err)
		}
	}
	if store.touches != 0 {
		t.Fatalf("Get wrote Seen %d times within the first minute", store.touches)
	}
	c.Add(15 * time.Second)
	got, err := ss.Get(ctx, secret)
	if err != nil {
		t.Fatal(err)
	}
	if store.touches != 1 || !got.Seen.Equal(c.Now()) {
		t.Fatalf("after a minute: %d touches, seen %v", store.touches, got.Seen)
	}
}

func testWatch(t *testing.T, b Backend) {
	open := b.New(t)
	c := &clock{now: t0}
	one, two := sessions(open(), c), sessions(open(), c)
	two.Poll = 10 * time.Millisecond
	ctx := context.Background()
	secret, err := one.Start(ctx, identity.Session{Principal: ana})
	if err != nil {
		t.Fatal(err)
	}
	ended, stop := two.Watch(identity.IDOf(secret))
	defer stop()
	select {
	case <-ended:
		t.Fatal("the watch fired while the session is live")
	case <-time.After(50 * time.Millisecond):
	}
	if err := one.Drop(ctx, secret); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the watch did not report the sign-out")
	}
}
