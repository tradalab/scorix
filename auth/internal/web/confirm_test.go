package web

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/totp"
)

func TestConfirmingItIsYouTakesEverySecondFactorTheUserHas(t *testing.T) {
	s, st := storesSite(t, Options{MFAACR: "mfa"})
	ana := s.user(t, identity.User{Login: "ana"}, goodPassword)
	b := browserFor(t)
	s.signIn(t, b, "ana", goodPassword, "/")
	secret := enrolTOTP(t, st, ana.ID)
	before, _ := s.session(t, b)

	if _, page := read(t)(b.Get(s.URL + "/auth/confirm?next=/keys")); !strings.Contains(page, `name="code"`) {
		t.Fatalf("the confirm page of a user with an authenticator asks for no code: %q", page)
	}
	good := totp.Code(secret, s.clock.at())
	for name, form := range map[string]url.Values{
		"the password alone": {"password": {goodPassword}},
		"a wrong code":       {"password": {goodPassword}, "code": {"000000"}},
		"a wrong password":   {"password": {"not the passphrase"}, "code": {good}},
	} {
		if code, _ := s.postHere(t, b, "/auth/confirm", form); code != http.StatusUnauthorized {
			t.Fatalf("%s confirmed: %d", name, code)
		}
	}
	if now, _ := s.session(t, b); !now.Info.AuthTime.Equal(before.Info.AuthTime) {
		t.Fatal("a refused confirmation renewed the sign-in time")
	}
	if ok, err := s.srv.Confirmable(context.Background(), ana.ID, "mfa"); err != nil || !ok {
		t.Fatalf("a password and a code meet the second-factor acr: %v %v", ok, err)
	}
	if code, page := s.postHere(t, b, "/auth/confirm", url.Values{"password": {goodPassword}, "code": {good}, "next": {"/keys"}}); code != 200 {
		t.Fatalf("both factors: %d %q", code, alert(page))
	}
	if sess, ok := s.session(t, b); !ok || sess.Info.Acr != "mfa" || !slices.Contains(sess.Info.Amr, "otp") {
		t.Fatalf("the session after both factors: %+v %v", sess.Info, ok)
	}
}

func TestAUserWithAPasskeyCannotConfirmWithThePasswordAlone(t *testing.T) {
	s, st, _ := passkeySite(t, Options{})
	ana := s.user(t, identity.User{Login: "ana"}, goodPassword)
	b := browserFor(t)
	s.signIn(t, b, "ana", goodPassword, "/")
	storedPasskey(t, st, newAuthenticator(t), ana.ID, 0)
	if _, page := read(t)(b.Get(s.URL + "/auth/confirm")); strings.Contains(page, `name="password"`) {
		t.Fatalf("the confirm page offers the password alone: %q", page)
	}
	if code, _ := s.postHere(t, b, "/auth/confirm", url.Values{"password": {goodPassword}}); code != http.StatusUnauthorized {
		t.Fatalf("the password alone confirmed: %d", code)
	}
}
