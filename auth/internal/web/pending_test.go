package web

import (
	"context"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/memory"
)

func TestOneAddressHoldsAtMostTwentyPendingOIDCSignIns(t *testing.T) {
	s := oidcSite(t, newIdP(t))
	b := browserFor(t)
	b.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	var first string
	for i := range identity.PendingPerIP + 5 {
		res, err := b.Get(s.URL + "/auth/login")
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		s.clock.add(time.Second)
		if i == 0 {
			loc, err := url.Parse(res.Header.Get("Location"))
			if err != nil {
				t.Fatal(err)
			}
			first = loc.Query().Get("state")
		}
	}
	mem := s.srv.pend.(*memory.Pending)
	held := mem.Len(kindOIDC)
	_, err := mem.Get(context.Background(), kindOIDC, oidcKey(first), s.clock.at())
	kept := err == nil
	if held != identity.PendingPerIP {
		t.Fatalf("one address holds %d pending sign-ins", held)
	}
	if kept || first == "" {
		t.Fatal("the oldest sign-in of that address was kept")
	}
}

func TestOneAddressHoldsAtMostTwentyPasskeyCeremonies(t *testing.T) {
	s, _, _ := passkeySite(t, Options{})
	for range identity.PendingPerIP + 5 {
		b := browserFor(t)
		read(t)(b.Get(s.URL + "/auth/login"))
		if code, got := s.postHere(t, b, "/auth/passkey/begin", url.Values{}); code != http.StatusOK {
			t.Fatalf("begin: %d %q", code, got)
		}
	}
	held := s.srv.pend.(*memory.Pending).Len(kindPasskey)
	if held != identity.PendingPerIP {
		t.Fatalf("one address holds %d passkey ceremonies", held)
	}
}
