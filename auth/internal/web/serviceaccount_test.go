package web

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/password"
	"github.com/tradalab/scorix/kernel"
)

func TestNoSignInPathLetsAServiceAccountIn(t *testing.T) {
	ctx := context.Background()
	p := newIdP(t)
	s, st, _ := passkeySite(t, Options{Providers: []Provider{p.provider()}})
	bot, err := s.srv.Accounts().Create(ctx, identity.User{Login: "bot", Kind: identity.Service}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	phc, err := password.Hash(goodPassword)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(s.dir.SetPassword(ctx, bot.ID, phc), s.dir.Link(ctx, bot.ID, oidcSource+p.URL, "zitadel-ana")); err != nil {
		t.Fatal(err)
	}
	key := newAuthenticator(t)
	storedPasskey(t, st, key, bot.ID, 0)
	if code, _ := s.signIn(t, browserFor(t), "bot", goodPassword, "/"); code != http.StatusUnauthorized {
		t.Errorf("a password signed a service account in: %d", code)
	}
	if code, _ := s.usePasskey(t, browserFor(t), key, "/auth/login"); code != http.StatusUnauthorized {
		t.Errorf("a passkey signed a service account in: %d", code)
	}
	if code, _ := read(t)(browserFor(t).Get(s.URL + "/auth/login?provider=")); code != http.StatusForbidden {
		t.Errorf("a provider signed a service account in: %d", code)
	}
	if _, err := s.srv.BeginPasskey(ctx, bot.ID, "handle"); !errors.Is(err, ErrServiceAccount) {
		t.Errorf("a passkey registration for a service account: %v", err)
	}
	if live, err := s.sessions.Store.BySubject(ctx, kernel.Principal{Kind: kernel.User, ID: bot.ID}); err != nil || len(live) != 0 {
		t.Errorf("a service account holds %d sessions, %v", len(live), err)
	}
}

func TestAServiceAccountMadeByACallerOutsideTheDirectoryHasNoOwnerAndIsNotSwept(t *testing.T) {
	ctx := context.Background()
	acc := localSite(t, Options{}).srv.Accounts()
	proxied := kernel.WithPrincipal(ctx, kernel.Principal{Kind: kernel.User, ID: "someone@proxy.example"})
	for login, u := range map[string]identity.User{"ci": {Login: "ci", Kind: identity.Service}, "cd": {Login: "cd", Kind: identity.Service, Owner: "ghost"}} {
		made, err := acc.Create(proxied, u, "", nil)
		if err != nil || made.Owner != "" {
			t.Fatalf("%s: owner %q, %v, want none", login, made.Owner, err)
		}
	}
	if n, err := acc.DisableInactive(ctx, 0); err != nil || n != 0 {
		t.Fatalf("the sweep disabled %d service accounts as orphans, %v", n, err)
	}
}

type loginTakenMeanwhile struct {
	identity.AccountStore
	once *sync.Once
	take func()
}

func (d loginTakenMeanwhile) ByLogin(ctx context.Context, login string) (identity.User, error) {
	u, err := d.AccountStore.ByLogin(ctx, login)
	if errors.Is(err, identity.ErrNoUser) {
		d.once.Do(d.take)
	}
	return u, err
}

func TestAnAdminResetWhoseLoginIsTakenMeanwhileResetsThatUser(t *testing.T) {
	eachStore(t, func(t *testing.T, one, two *Accounts) {
		if strings.HasSuffix(t.Name(), "/sqlite") {
			t.Skip("one SQLite connection runs no other writer inside the reset")
		}
		ctx := context.Background()
		var taken identity.User
		other := *two
		one.Directory = loginTakenMeanwhile{one.Directory, &sync.Once{}, func() {
			var err error
			if taken, err = other.Create(ctx, identity.User{Login: "rescue"}, "", nil); err != nil {
				t.Error(err)
			}
		}}
		u, created, err := one.ResetAdmin(ctx, "rescue", goodPassword)
		if err != nil || created || u.ID != taken.ID {
			t.Fatalf("ResetAdmin = %s created %v, %v; want the user %s made meanwhile", u.ID, created, err, taken.ID)
		}
	})
}

func TestReplicasResettingTheAdminTogetherAllSucceedAndLeaveItUnlimited(t *testing.T) {
	eachStore(t, func(t *testing.T, one, two *Accounts) {
		ctx := context.Background()
		for _, login := range []string{"root", "rescue"} {
			if login == "root" {
				u, err := one.Create(ctx, identity.User{Login: login, ExpiresAt: new(time.Now().Add(time.Hour))}, goodPassword, nil)
				if err != nil {
					t.Fatal(err)
				}
				if err := one.Bind(ctx, identity.RoleBinding{SubjectKind: identity.SubjectUser, SubjectID: u.ID, Role: testAdminRole, Expires: time.Now().Add(time.Hour)}); err != nil {
					t.Fatal(err)
				}
			}
			var wg sync.WaitGroup
			for _, acc := range []*Accounts{one, two, one, two} {
				wg.Go(func() {
					if _, _, err := acc.ResetAdmin(ctx, login, goodPassword+" again"); err != nil {
						t.Errorf("%s: %v", login, err)
					}
				})
			}
			wg.Wait()
			u, err := two.Directory.ByLogin(ctx, login)
			if err != nil || u.Disabled || u.ExpiresAt != nil {
				t.Fatalf("%s after the resets: %+v, %v", login, u, err)
			}
			bs, err := two.Stores.Bindings.Bindings(ctx, identity.SubjectUser, u.ID)
			if err != nil || len(bs) != 1 || bs[0].Role != testAdminRole || !bs[0].Expires.IsZero() {
				t.Fatalf("%s holds %+v, %v; want one permanent admin binding", login, bs, err)
			}
		}
	})
}
