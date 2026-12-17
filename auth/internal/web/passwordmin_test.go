package web

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/password"
)

func TestASingleFactorPasswordNeedsFifteenCharacters(t *testing.T) {
	s, st := storesSite(t, Options{Local: true})
	ctx := context.Background()
	acc := s.srv.Accounts()
	const fourteen = "tangerine sky!"
	if _, err := acc.Create(ctx, identity.User{Login: "new"}, fourteen, nil); !errors.Is(err, password.ErrTooShort) {
		t.Fatalf("a new user with a 14-character password: %v", err)
	}
	u := s.user(t, identity.User{Login: "ana"}, goodPassword)
	if _, err := acc.SetPassword(ctx, u, fourteen, false, ""); !errors.Is(err, password.ErrTooShort) {
		t.Fatalf("a user with no second factor took a 14-character password: %v", err)
	}
	if p, err := acc.PasswordPolicy(ctx, u.ID); err != nil || p.MinLen() != password.SingleFactorMin {
		t.Fatalf("single-factor policy: %+v %v", p, err)
	}
	enrolTOTP(t, st, u.ID)
	if p, err := acc.PasswordPolicy(ctx, u.ID); err != nil || p.MinLen() != 8 {
		t.Fatalf("policy with a second factor: %+v %v", p, err)
	}
	const nine = "plum jam!"
	u, err := acc.SetPassword(ctx, u, nine, false, "")
	if err != nil {
		t.Fatalf("a user with TOTP could not take a 9-character password: %v", err)
	}
	if err := st.MFA.DeleteFactor(ctx, u.ID, identity.FactorTOTP); err != nil {
		t.Fatal(err)
	}
	if code, page := s.signIn(t, browserFor(t), "ana", nine, "/"); code != http.StatusOK || !strings.HasPrefix(page, u.ID+" ") {
		t.Fatalf("a password set under the old minimum no longer signs in: %d %q", code, alert(page))
	}
}

func TestThePasswordPageNamesTheMinimumOfItsUser(t *testing.T) {
	s, _ := storesSite(t, Options{Local: true})
	code, page := read(t)(browserFor(t).Get(s.URL + "/auth/invite"))
	if code != http.StatusOK || !strings.Contains(page, `minlength="15"`) {
		t.Fatalf("the invite page does not ask a new user for 15 characters: %d", code)
	}
}
