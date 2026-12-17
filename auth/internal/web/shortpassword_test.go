package web

import (
	"context"
	"testing"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/memory"
)

func TestLosingTheLastSecondFactorMakesAShortPasswordMustChange(t *testing.T) {
	ctx := context.Background()
	s := localSite(t, Options{})
	mfa := memory.NewMFA()
	teams := memory.NewTeams()
	s.srv.AttachStores(identity.Stores{Teams: teams, Bindings: teams, MFA: mfa}, nil)
	acc := s.srv.Accounts()
	for _, c := range []struct {
		login, pw  string
		mustChange bool
	}{{"short", "ten chars!", true}, {"long", goodPassword, false}} {
		u := s.user(t, identity.User{Login: c.login}, goodPassword)
		if err := mfa.PutFactor(ctx, identity.Factor{UserID: u.ID, Kind: identity.FactorTOTP, Secret: []byte("12345678901234567890")}); err != nil {
			t.Fatal(err)
		}
		u, err := acc.SetPassword(ctx, u, c.pw, false, "")
		if err != nil {
			t.Fatalf("%s: %v", c.login, err)
		}
		if u, err = acc.ResetMFA(ctx, u); err != nil {
			t.Fatal(err)
		}
		if got, _ := s.dir.Get(ctx, u.ID); got.MustChange != c.mustChange {
			t.Errorf("%s after losing its second factor: MustChange = %v, want %v", c.login, got.MustChange, c.mustChange)
		}
	}
}
