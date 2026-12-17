package web

import (
	"context"
	"errors"
	"testing"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/memory"
	"github.com/tradalab/scorix/kernel"
)

func TestAuthorizeRefusesAnEmptyOrUnknownTargetBeforeAskingTheGuard(t *testing.T) {
	ctx := kernel.WithPrincipal(context.Background(), kernel.Principal{Kind: kernel.User, ID: "root"})
	var asked []Action
	s := localSite(t, Options{Guard: func(_ context.Context, _ *Accounts, act Action, _ Target) error {
		asked = append(asked, act)
		return nil
	}})
	acc := s.srv.Accounts()
	ana := s.user(t, identity.User{Login: "ana"}, goodPassword)
	asked = nil
	for _, c := range []struct {
		act  Action
		t    Target
		want error
	}{
		{ActDeleteUser, Target{Kind: TargetUser}, ErrNoTarget},
		{"", UserTarget(ana.ID), ErrNoTarget},
		{ActDeleteUser, Target{Kind: "planet", ID: "earth"}, ErrNoTarget},
		{ActDeleteUser, UserTarget("ghost"), identity.ErrNoUser},
		{ActRemoveMember, Target{Kind: TargetTeam, ID: "ghost", Member: ana.ID}, identity.ErrNoTeam},
	} {
		if _, err := acc.Authorize(ctx, c.act, c.t); !errors.Is(err, c.want) {
			t.Errorf("Authorize(%s, %+v) = %v, want %v", c.act, c.t, err, c.want)
		}
	}
	if len(asked) != 0 {
		t.Fatalf("the guard was asked about targets that do not exist: %v", asked)
	}
	if _, err := acc.Authorize(ctx, ActDeleteUser, UserTarget(ana.ID)); err != nil || len(asked) != 1 || asked[0] != ActDeleteUser {
		t.Fatalf("a real target: %v, guard asked %v", err, asked)
	}
}

func TestEveryAccountsChangeGoesThroughTheGuard(t *testing.T) {
	ctx := kernel.WithPrincipal(context.Background(), kernel.Principal{Kind: kernel.User, ID: "root"})
	refused := errors.New("refused by the guard")
	var (
		asked []Action
		armed bool
	)
	s := localSite(t, Options{Guard: func(_ context.Context, _ *Accounts, act Action, _ Target) error {
		if !armed {
			return nil
		}
		asked = append(asked, act)
		return refused
	}})
	teams := memory.NewTeams()
	s.srv.AttachStores(identity.Stores{Teams: teams, Bindings: teams, Tokens: memory.NewTokens()}, nil)
	acc := s.srv.Accounts()
	ana := s.user(t, identity.User{Login: "ana"}, goodPassword)
	armed = true
	changes := map[Action]func() error{
		ActUpdateUser:    func() error { _, err := acc.Update(ctx, ana.ID, UserChange{Name: new("Ana")}); return err },
		ActDisableUser:   func() error { _, err := acc.Update(ctx, ana.ID, UserChange{Disabled: new(true)}); return err },
		ActChangeLogin:   func() error { _, err := acc.Update(ctx, ana.ID, UserChange{Email: new("a@x.example")}); return err },
		ActDeleteUser:    func() error { return acc.Delete(ctx, ana.ID) },
		ActSetPassword:   func() error { _, err := acc.SetPassword(ctx, ana, goodPassword+"!", false, ""); return err },
		ActResetMFA:      func() error { _, err := acc.ResetMFA(ctx, ana); return err },
		ActClearThrottle: func() error { return acc.ClearThrottle(ctx, ana) },
		ActRevokeTokens:  func() error { _, err := acc.RevokeTokens(ctx, ana, "admin"); return err },
		ActCreateUser:    func() error { _, err := acc.Create(ctx, identity.User{Login: "bo"}, goodPassword, nil); return err },
		ActCreateTeam:    func() error { _, err := acc.CreateTeam(ctx, "ops"); return err },
		ActBind: func() error {
			return acc.Bind(ctx, identity.RoleBinding{SubjectKind: identity.SubjectUser, SubjectID: ana.ID, Role: "x"})
		},
		ActUnbind: func() error {
			return acc.Unbind(ctx, identity.RoleBinding{SubjectKind: identity.SubjectUser, SubjectID: ana.ID, Role: "x"})
		},
	}
	for act, change := range changes {
		asked = nil
		if err := change(); !errors.Is(err, refused) || len(asked) != 1 || asked[0] != act {
			t.Errorf("%s: %v, guard asked %v", act, err, asked)
		}
	}
}

func TestAGrantMayNameAUserSignedInElsewhereButNotATeamThatDoesNotExist(t *testing.T) {
	ctx := context.Background()
	acc := localSite(t, Options{}).srv.Accounts()
	if _, err := acc.Authorize(ctx, ActGrant, Target{Kind: TargetGrant, ID: "from-a-proxy", Subject: identity.SubjectUser}); err != nil {
		t.Fatalf("a grant to a user a proxy signs in: %v", err)
	}
	if _, err := acc.Authorize(ctx, ActGrant, Target{Kind: TargetGrant, ID: "ghost", Subject: identity.SubjectTeam}); !errors.Is(err, identity.ErrNoTeam) {
		t.Fatalf("a grant to a team that does not exist: %v", err)
	}
}
