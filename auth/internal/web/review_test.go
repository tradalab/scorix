package web

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/tradalab/scorix/auth/identity"
)

func TestTheLastAdminCannotBeDisabledDeletedOrDemoted(t *testing.T) {
	ctx := context.Background()
	s, st := storesSite(t, Options{})
	acc := s.srv.Accounts()
	root := s.user(t, identity.User{Login: "root"}, goodPassword, testAdminRole)
	ana := s.user(t, identity.User{Login: "ana"}, goodPassword)
	if _, err := acc.Update(ctx, root.ID, UserChange{Disabled: new(true)}); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("disabling the last admin = %v, want ErrLastAdmin", err)
	}
	if err := acc.Delete(ctx, root.ID); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("deleting the last admin = %v, want ErrLastAdmin", err)
	}
	if _, err := acc.SetRoles(ctx, root, nil); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("demoting the last admin = %v, want ErrLastAdmin", err)
	}
	direct := identity.RoleBinding{SubjectKind: identity.SubjectUser, SubjectID: root.ID, Role: testAdminRole}
	if err := acc.CheckUnbind(ctx, direct); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("revoking the last admin binding = %v, want ErrLastAdmin", err)
	}
	if got, _ := s.dir.Get(ctx, root.ID); got.Disabled {
		t.Fatal("the last admin was disabled anyway")
	}

	ops := identity.Team{ID: "t-ops", Name: "ops", Source: identity.TeamManual}
	if err := st.Teams.CreateTeam(ctx, ops); err != nil {
		t.Fatal(err)
	}
	if err := st.Teams.AddMember(ctx, ops.ID, ana.ID, identity.TeamManual); err != nil {
		t.Fatal(err)
	}
	team := identity.RoleBinding{SubjectKind: identity.SubjectTeam, SubjectID: ops.ID, Role: testAdminRole}
	if err := st.Bindings.Bind(ctx, team); err != nil {
		t.Fatal(err)
	}
	if _, err := acc.SetRoles(ctx, root, nil); err != nil {
		t.Fatalf("demoting root while ana holds admin through a team: %v", err)
	}
	if err := acc.CheckLeave(ctx, ops.ID, ana.ID); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("taking the last admin out of the team = %v, want ErrLastAdmin", err)
	}
	if err := acc.CheckUnbind(ctx, team); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("revoking the team's admin binding = %v, want ErrLastAdmin", err)
	}
	if _, err := acc.Update(ctx, ana.ID, UserChange{Disabled: new(true)}); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("disabling the last team admin = %v, want ErrLastAdmin", err)
	}
	if err := acc.CheckUnbind(ctx, identity.RoleBinding{SubjectKind: identity.SubjectTeam, SubjectID: ops.ID, Role: "viewer"}); err != nil {
		t.Fatalf("revoking another role: %v", err)
	}
}

func TestTheLastAdminHeldOnTheUserIsKeptToo(t *testing.T) {
	s := localSite(t, Options{})
	root := s.user(t, identity.User{Login: "root"}, goodPassword, testAdminRole)
	if _, err := s.srv.Accounts().Update(context.Background(), root.ID, UserChange{Disabled: new(true)}); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("disabling the last admin kept on the user = %v, want ErrLastAdmin", err)
	}
}

func TestTheDormantSweepNeverDisablesTheLastAdmin(t *testing.T) {
	ctx := context.Background()
	s, _ := storesSite(t, Options{})
	acc := s.srv.Accounts()
	ana := s.user(t, identity.User{Login: "ana"}, goodPassword)
	bo := s.user(t, identity.User{Login: "bo"}, goodPassword, testAdminRole)
	root := s.user(t, identity.User{Login: "root"}, goodPassword, testAdminRole)
	s.clock.add(100 * 24 * time.Hour)
	n, err := acc.DisableInactive(ctx, 90*24*time.Hour)
	if err != nil || n != 2 {
		t.Fatalf("DisableInactive = %d %v, want ana and one of the two admins", n, err)
	}
	for _, c := range []struct {
		u    identity.User
		want bool
	}{{ana, true}, {bo, true}, {root, false}} {
		if got, _ := s.dir.Get(ctx, c.u.ID); got.Disabled != c.want {
			t.Errorf("%s disabled = %v, want %v", c.u.Login, got.Disabled, c.want)
		}
	}
	if n, _ := acc.DisableInactive(ctx, 90*24*time.Hour); n != 0 {
		t.Fatalf("a second run disabled %d, the last admin among them", n)
	}
	root, _ = s.dir.Get(ctx, root.ID)
	past := s.clock.at().Add(-time.Minute)
	root.ExpiresAt = &past
	if err := s.dir.Update(ctx, root); err != nil {
		t.Fatal(err)
	}
	if n, err := acc.DisableInactive(ctx, 90*24*time.Hour); err != nil || n != 1 {
		t.Fatalf("an expired last admin: %d %v, want it disabled as set", n, err)
	}
}

func TestATokenOnlyUserIsNotDormantWhileTheTokenIsUsed(t *testing.T) {
	ctx := context.Background()
	s, st := storesSite(t, Options{})
	s.user(t, identity.User{Login: "root"}, goodPassword, testAdminRole)
	ana := s.user(t, identity.User{Login: "ana"}, goodPassword)
	bo := s.user(t, identity.User{Login: "bo"}, goodPassword)
	hash := sha256.Sum256([]byte("scx_ana"))
	if err := st.Tokens.PutToken(ctx, identity.Token{Hash: hash, UserID: ana.ID, Name: "ci", Abilities: []string{"*"}, Created: s.clock.at()}); err != nil {
		t.Fatal(err)
	}
	s.clock.add(100 * 24 * time.Hour)
	if err := st.Tokens.Touch(ctx, hash, s.clock.at().Add(-24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if n, err := s.srv.Accounts().DisableInactive(ctx, 90*24*time.Hour); err != nil || n != 1 {
		t.Fatalf("DisableInactive = %d %v, want only bo", n, err)
	}
	if got, _ := s.dir.Get(ctx, ana.ID); got.Disabled {
		t.Fatal("a user whose token was used yesterday was disabled as dormant")
	}
	if got, _ := s.dir.Get(ctx, bo.ID); !got.Disabled {
		t.Fatal("a dormant user without tokens stayed enabled")
	}
}

func TestADeletedIdPUserIsNotRecreatedOnNextSignIn(t *testing.T) {
	ctx := context.Background()
	p := newIdP(t)
	s := localSite(t, Options{Providers: []Provider{p.provider()}})
	if code, _ := read(t)(browserFor(t).Get(s.URL + "/auth/login?provider=")); code != 200 {
		t.Fatalf("the first sign-in: %d", code)
	}
	source := "oidc:" + p.URL
	jit, err := s.dir.BySource(ctx, source, "zitadel-ana")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.srv.Accounts().Delete(ctx, jit.ID); err != nil {
		t.Fatal(err)
	}
	if code, _ := read(t)(browserFor(t).Get(s.URL + "/auth/login?provider=")); code != http.StatusForbidden {
		t.Fatalf("a deleted IdP user signed in again: %d", code)
	}
	if n, _ := s.dir.Count(ctx); n != 0 {
		t.Fatalf("the sign-in made %d users", n)
	}
	stone, err := s.dir.Tombstone(ctx, source, "zitadel-ana")
	if err != nil || stone.UserID != jit.ID || stone.Login != jit.Login {
		t.Fatalf("tombstone = %+v %v", stone, err)
	}
	if err := s.dir.LiftTombstone(ctx, source, "zitadel-ana"); err != nil {
		t.Fatal(err)
	}
	if code, _ := read(t)(browserFor(t).Get(s.URL + "/auth/login?provider=")); code != 200 {
		t.Fatalf("a sign-in after the block was lifted: %d", code)
	}
}

func TestAnIdPUserHasNoLocalPasswordNorAResetLink(t *testing.T) {
	s, _, box := magicSite(t)
	idp := s.user(t, identity.User{Login: "idp", Email: "idp@example.com", Source: "oidc:https://idp.example"}, "")
	if _, err := s.srv.Accounts().SetPassword(context.Background(), idp, "a brand new passphrase", true, ""); !errors.Is(err, ErrIdPPassword) {
		t.Fatalf("a local password for an IdP user = %v, want ErrIdPPassword", err)
	}
	if code, _ := s.forgot(t, "idp@example.com"); code != 200 {
		t.Fatalf("the forgot form: %d", code)
	}
	box.none(t)
}

func TestAPasswordResetRevokesTheUsersTokens(t *testing.T) {
	ctx := context.Background()
	s, st, box := magicSite(t)
	log := &eventLog{}
	s.srv.opts.Hooks = log.hooks()
	ana := s.user(t, identity.User{Login: "ana", Email: "ana@example.com"}, goodPassword)
	hash := sha256.Sum256([]byte("scx_ana"))
	if err := st.Tokens.PutToken(ctx, identity.Token{Hash: hash, UserID: ana.ID, Name: "ci", Created: s.clock.at()}); err != nil {
		t.Fatal(err)
	}
	s.forgot(t, "ana")
	link := resetLink.FindStringSubmatch(box.next(t).text)
	if code, _ := s.reset(t, browserFor(t), link[1], "a brand new passphrase for ana"); code != 200 {
		t.Fatalf("reset: %d", code)
	}
	if _, err := st.Tokens.Token(ctx, hash); !errors.Is(err, identity.ErrNoToken) {
		t.Fatalf("the token outlived a password reset: %v", err)
	}
	revoked := false
	for _, e := range log.of(identity.EventCredentialChanged) {
		revoked = revoked || e.Data["credential"] == "token" && e.Data["change"] == "revoke"
	}
	if !revoked {
		t.Fatal("no credential.changed for the revoked tokens")
	}
}

func TestTheEndSessionURLKeepsTheQueryTheProviderGaveIt(t *testing.T) {
	got, err := url.Parse(withQuery("https://id.example/end?p=policy", url.Values{"client_id": {"app"}}))
	if err != nil || got.Query().Get("p") != "policy" || got.Query().Get("client_id") != "app" {
		t.Fatalf("%v %v", got, err)
	}
}
