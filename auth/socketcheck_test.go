package auth

import (
	"context"
	"errors"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tradalab/scorix/app"
	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/memory"
	"github.com/tradalab/scorix/auth/internal/web"
	"github.com/tradalab/scorix/kernel"
)

type flakySessions struct {
	*memory.Sessions
	down atomic.Bool
}

func (f *flakySessions) Get(ctx context.Context, id [32]byte) (identity.Session, error) {
	if f.down.Load() {
		return identity.Session{}, errors.New("the session store is unreachable")
	}
	return f.Sessions.Get(ctx, id)
}

func watchedSocket(t *testing.T) (touch func() bool, store *flakySessions, advance func(time.Duration)) {
	t.Helper()
	a, err := newApp(app.Options{URL: "scorix://app/index.html"})
	if err != nil {
		t.Fatal(err)
	}
	store = &flakySessions{Sessions: memory.NewSessions()}
	var mu sync.Mutex
	clock := time.Now()
	sessions := a.web().sessions
	sessions.Store = store
	sessions.Now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return clock
	}
	secret, err := sessions.Start(context.Background(), identity.Session{Principal: kernel.Principal{Kind: kernel.User, ID: "u1"}})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/ipc", nil)
	r.Header.Set("Cookie", web.NewCookies("scorix").Session(false)+"="+secret)
	done := make(chan struct{})
	t.Cleanup(func() { close(done) })
	touch = a.watchWebSession(r, done, func() {})
	advance = func(d time.Duration) {
		mu.Lock()
		clock = clock.Add(d)
		mu.Unlock()
	}
	return touch, store, advance
}

func TestASocketClosesWhenItsSessionCannotBeChecked(t *testing.T) {
	touch, store, advance := watchedSocket(t)
	store.down.Store(true)
	advance(socketRecheckEvery)
	for i := 1; i < socketCheckFailures; i++ {
		if !touch() {
			t.Fatalf("failure %d closed the socket before the bound", i)
		}
	}
	if touch() {
		t.Fatalf("the socket stayed open after %d failed checks", socketCheckFailures)
	}
}

func TestASocketRetriesAFailedCheckOnTheNextMessageAndRecovers(t *testing.T) {
	touch, store, advance := watchedSocket(t)
	store.down.Store(true)
	advance(socketRecheckEvery)
	if !touch() {
		t.Fatal("one failed check closed the socket")
	}
	store.down.Store(false)
	if !touch() {
		t.Fatal("a check that worked on retry closed the socket")
	}
	store.down.Store(true)
	if !touch() {
		t.Fatal("the next message rechecked before thirty seconds after a good check")
	}
}

func TestASocketClosesWhenItsSessionStaysUncheckableForTwoMinutes(t *testing.T) {
	touch, store, advance := watchedSocket(t)
	store.down.Store(true)
	advance(socketRecheckEvery)
	if !touch() {
		t.Fatal("one failed check closed the socket")
	}
	store.down.Store(false)
	advance(time.Minute)
	if !touch() {
		t.Fatal("a good retry closed the socket")
	}
	store.down.Store(true)
	advance(socketRecheckEvery)
	if !touch() {
		t.Fatal("one failure after a good check closed the socket")
	}
	advance(socketCheckGrace)
	if touch() {
		t.Fatal("the socket stayed open two minutes after its last good check")
	}
}

func TestASocketWhoseSessionCouldNotBeReadAtOpenStillChecksIt(t *testing.T) {
	a, err := newApp(app.Options{URL: "scorix://app/index.html"})
	if err != nil {
		t.Fatal(err)
	}
	store := &flakySessions{Sessions: memory.NewSessions()}
	store.down.Store(true)
	a.web().sessions.Store = store
	r := httptest.NewRequest("GET", "/ipc", nil)
	r.Header.Set("Cookie", web.NewCookies("scorix").Session(false)+"=unknown")
	done := make(chan struct{})
	defer close(done)
	touch := a.watchWebSession(r, done, func() {})
	for i := 1; i < socketCheckFailures; i++ {
		_ = touch()
	}
	if touch() {
		t.Fatal("a session unreadable since the socket opened never closed it")
	}
}

func TestADeadSessionCookieLeavesASocketAPeerRuleSignedInOpen(t *testing.T) {
	signedInByPeers(t)
	a := peerApp(t, app.Options{}, "")
	r := httptest.NewRequest("GET", "/ipc", nil)
	r.RemoteAddr = "203.0.113.6:5000"
	r.Header.Set("Cookie", web.NewCookies("scorix").Session(false)+"=dead")
	done := make(chan struct{})
	defer close(done)
	if touch := a.watchWebSession(r, done, func() {}); !touch() {
		t.Fatal("the dead cookie closed a socket the peer rule authenticated")
	}
	r.RemoteAddr = "198.51.100.1:5000"
	if touch := a.watchWebSession(r, done, func() {}); touch() {
		t.Fatal("a dead cookie with nothing else to sign in with kept the socket open")
	}
}
