package identity_test

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/memory"
	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
)

func fromCookie(call kernel.Call) string {
	c, err := (&http.Request{Header: call.Header}).Cookie("scorix_session")
	if err != nil {
		return ""
	}
	return c.Value
}

func call(secret string) kernel.Call {
	h := http.Header{}
	if secret != "" {
		h.Set("Cookie", "scorix_session="+secret)
	}
	return kernel.Call{Header: h}
}

func TestTheAuthenticatorTakesOnlyALiveSessionCookie(t *testing.T) {
	ss := identity.NewSessions(memory.NewSessions())
	ana := kernel.Principal{Kind: kernel.User, ID: "ana"}
	ctx := context.Background()
	secret, err := ss.Start(ctx, identity.Session{Principal: ana, Groups: []string{"ops"}, Info: kernel.AuthInfo{Acr: "mfa"}})
	if err != nil {
		t.Fatal(err)
	}
	auth := ss.Authenticator(fromCookie)

	got, err := auth.Authenticate(ctx, call(secret))
	if err != nil {
		t.Fatal(err)
	}
	p, _ := kernel.PrincipalFrom(got)
	info, _ := kernel.AuthInfoFrom(got)
	handle := identity.Session{ID: identity.IDOf(secret)}.Handle()
	if p != ana || info.Acr != "mfa" || info.Session != handle || !slices.Equal(identity.GroupsFrom(got), []string{"ops"}) {
		t.Errorf("principal %+v, info %+v, groups %v", p, info, identity.GroupsFrom(got))
	}

	if _, err := auth.Authenticate(ctx, call("")); !errors.Is(err, kernel.ErrNotMine) {
		t.Errorf("no cookie: err = %v, want ErrNotMine", err)
	}
	if err := ss.Drop(ctx, secret); err != nil {
		t.Fatal(err)
	}
	_, err = auth.Authenticate(ctx, call(secret))
	if fault.CodeOf(err) != fault.CodeUnauthenticated {
		t.Errorf("ended session: err = %v, want unauthenticated", err)
	}
}

func TestEndTakesOnlyTheOwnersHandle(t *testing.T) {
	ss := identity.NewSessions(memory.NewSessions())
	ana, bo := kernel.Principal{Kind: kernel.User, ID: "ana"}, kernel.Principal{Kind: kernel.User, ID: "bo"}
	ctx := context.Background()
	secret, err := ss.Start(ctx, identity.Session{Principal: ana})
	if err != nil {
		t.Fatal(err)
	}
	h := identity.Session{ID: identity.IDOf(secret)}.Handle()
	if ok, err := ss.End(ctx, bo, h); ok || err != nil {
		t.Fatalf("another user ended the session: %v, %v", ok, err)
	}
	if ok, err := ss.End(ctx, ana, h); !ok || err != nil {
		t.Fatalf("End = %v, %v", ok, err)
	}
	if _, err := ss.Get(ctx, secret); !errors.Is(err, identity.ErrNoSession) {
		t.Fatalf("Get after End = %v", err)
	}
}

func TestWatchingAnUnknownSessionReportsItEnded(t *testing.T) {
	ss := identity.NewSessions(memory.NewSessions())
	ended, stop := ss.Watch(identity.IDOf("nobody"))
	defer stop()
	select {
	case <-ended:
	default:
		t.Fatal("the watch of an unknown session is open")
	}
}

type stampFunc func(kernel.Principal) (string, error)

func (f stampFunc) Stamp(_ context.Context, p kernel.Principal) (string, error) { return f(p) }

func TestAFailedStampCheckDeletesTheSessionAtOnce(t *testing.T) {
	ctx := context.Background()
	ana := kernel.Principal{Kind: kernel.User, ID: "ana"}
	for name, after := range map[string]func(kernel.Principal) (string, error){
		"user gone":   func(kernel.Principal) (string, error) { return "", identity.ErrUserGone },
		"stale stamp": func(kernel.Principal) (string, error) { return "s2", nil },
	} {
		stamp := func(kernel.Principal) (string, error) { return "s1", nil }
		store := memory.NewSessions()
		s := &identity.Sessions{Store: store, Stamps: stampFunc(func(p kernel.Principal) (string, error) { return stamp(p) })}
		secret, err := s.Start(ctx, identity.Session{Principal: ana})
		if err != nil {
			t.Fatal(err)
		}
		stamp = after
		if _, err := s.Get(ctx, secret); !errors.Is(err, identity.ErrNoSession) {
			t.Fatalf("%s: Get = %v", name, err)
		}
		if _, err := store.Get(ctx, identity.IDOf(secret)); !errors.Is(err, identity.ErrNoSession) {
			t.Fatalf("%s: the session row outlived the failed stamp check: %v", name, err)
		}
	}
}

func TestAStampSourceThatCannotAnswerLeavesTheSessionInPlace(t *testing.T) {
	ctx := context.Background()
	down := false
	store := memory.NewSessions()
	s := &identity.Sessions{Store: store, Stamps: stampFunc(func(kernel.Principal) (string, error) {
		if down {
			return "", errors.New("database is down")
		}
		return "s1", nil
	})}
	secret, err := s.Start(ctx, identity.Session{Principal: kernel.Principal{Kind: kernel.User, ID: "ana"}})
	if err != nil {
		t.Fatal(err)
	}
	down = true
	if _, err := s.Get(ctx, secret); err == nil || errors.Is(err, identity.ErrNoSession) {
		t.Fatalf("Get = %v", err)
	}
	if _, err := store.Get(ctx, identity.IDOf(secret)); err != nil {
		t.Fatalf("an outage ended the session: %v", err)
	}
}
