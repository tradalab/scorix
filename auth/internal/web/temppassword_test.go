package web

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/tradalab/scorix/auth/identity"
)

func TestATemporaryPasswordStopsSigningInAfterItsTTL(t *testing.T) {
	s := localSite(t, Options{TempPasswordTTL: 24 * time.Hour})
	ana := s.user(t, identity.User{Login: "ana", MustChange: true}, goodPassword)
	if ana.MustChangeSince.IsZero() {
		t.Fatal("a user made with a temporary password keeps no time for it")
	}
	s.clock.add(23 * time.Hour)
	if code, page := s.signIn(t, browserFor(t), "ana", goodPassword, "/keys"); code != 200 || !strings.Contains(page, `action="/auth/password"`) {
		t.Fatalf("a temporary password within its TTL: %d %s", code, page)
	}
	s.clock.add(2 * time.Hour)
	code, page := s.signIn(t, browserFor(t), "ana", goodPassword, "/keys")
	if code != http.StatusUnauthorized || alert(page) != "This temporary password has expired. Ask an administrator for a new one." {
		t.Fatalf("a temporary password past its TTL: %d %q", code, alert(page))
	}
	acc := s.srv.Accounts()
	u, err := acc.Directory.Get(context.Background(), ana.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := acc.SetPassword(context.Background(), u, goodPassword, true, ""); err != nil {
		t.Fatal(err)
	}
	if code, page := s.signIn(t, browserFor(t), "ana", goodPassword, "/keys"); code != 200 || !strings.Contains(page, `action="/auth/password"`) {
		t.Fatalf("a new temporary password from an admin: %d %s", code, page)
	}
}

func TestMustChangeTurnedOnWithoutANewPasswordNeverExpiresTheUsersOwn(t *testing.T) {
	s := localSite(t, Options{TempPasswordTTL: 24 * time.Hour})
	ana := s.user(t, identity.User{Login: "ana"}, goodPassword)
	acc := s.srv.Accounts()
	ctx := context.Background()
	ana, err := acc.Update(ctx, ana.ID, UserChange{MustChange: new(true)})
	if err != nil {
		t.Fatal(err)
	}
	s.clock.add(23 * time.Hour)
	if ana, err = acc.Update(ctx, ana.ID, UserChange{Name: new("Ana")}); err != nil {
		t.Fatal(err)
	}
	if _, err = acc.restamp(ctx, ana.ID, "", nil); err != nil {
		t.Fatal(err)
	}
	s.clock.add(100 * time.Hour)
	if code, page := s.signIn(t, browserFor(t), "ana", goodPassword, "/keys"); code != 200 || !strings.Contains(page, `action="/auth/password"`) {
		t.Fatalf("the user's own password with must change on, long after: %d %q", code, alert(page))
	}
}

func TestAForcedPasswordChangeRefusesTheTemporaryPasswordItself(t *testing.T) {
	s := localSite(t, Options{})
	s.user(t, identity.User{Login: "ana", MustChange: true}, goodPassword)
	b := browserFor(t)
	if code, page := s.signIn(t, b, "ana", goodPassword, "/keys"); code != 200 || !strings.Contains(page, `action="/auth/password"`) {
		t.Fatalf("sign in: %d %s", code, page)
	}
	code, page := s.post(t, b, "/auth/password", url.Values{"password": {goodPassword}, "repeat": {goodPassword}})
	if code != http.StatusBadRequest || alert(page) != "The new password must differ from the current one." {
		t.Fatalf("the temporary password was taken as the new one: %d %q", code, alert(page))
	}
}
