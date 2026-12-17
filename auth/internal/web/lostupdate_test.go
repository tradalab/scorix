package web

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/memory"
	"github.com/tradalab/scorix/auth/identity/sqlstore"
)

func eachStore(t *testing.T, run func(t *testing.T, one, two *Accounts)) {
	t.Run("memory", func(t *testing.T) {
		teams := memory.NewTeams()
		acc := &Accounts{Directory: memory.NewUsers(), Sessions: &identity.Sessions{Store: memory.NewSessions()}, AdminRole: testAdminRole,
			Stores: identity.Stores{Teams: teams, Bindings: teams, MFA: memory.NewMFA()}}
		run(t, acc, acc)
	})
	for _, r := range replicaDBs(t) {
		t.Run(r.name, func(t *testing.T) {
			a, b := replicaPair(t, r)
			if r.dialect == "sqlite" {
				a.SetMaxOpenConns(1)
				b = a
			}
			one, _ := sqlAccounts(t, a, sqlstore.New(a, nil))
			two, _ := sqlAccounts(t, b, sqlstore.New(b, nil))
			one.Stores.MFA, two.Stores.MFA = sqlstore.NewMFA(a, nil), sqlstore.NewMFA(b, nil)
			run(t, one, two)
		})
	}
}

func changesFromAStaleCopy(acc *Accounts, u identity.User) map[string]func(context.Context) error {
	return map[string]func(context.Context) error{
		"a profile edit": func(ctx context.Context) error {
			_, err := acc.UpdateProfile(ctx, u.ID, Profile{Name: new("Ana")})
			return err
		},
		"an admin's rename": func(ctx context.Context) error {
			_, err := acc.Update(ctx, u.ID, UserChange{Name: new("An")})
			return err
		},
		"a role change":          func(ctx context.Context) error { _, err := acc.SetRoles(ctx, u, []string{"viewer"}); return err },
		"a password reset":       func(ctx context.Context) error { _, err := acc.SetPassword(ctx, u, goodPassword, true, ""); return err },
		"a second factor change": func(ctx context.Context) error { _, err := acc.FactorsChanged(ctx, u, ""); return err },
		"a passkey change": func(ctx context.Context) error {
			_, err := acc.PasskeysChanged(ctx, u, "", PasskeyCreated, identity.Passkey{})
			return err
		},
		"a second factor reset": func(ctx context.Context) error { _, err := acc.ResetMFA(ctx, u); return err },
		"a grant to the user":   func(ctx context.Context) error { return acc.RestampSubject(ctx, identity.SubjectUser, u.ID) },
		"the provider's profile": func(ctx context.Context) error {
			_, err := acc.Update(ctx, u.ID, UserChange{Locale: new("vi"), EmailVerified: new(true)})
			return err
		},
		"a dormant sweep": func(ctx context.Context) error { _, err := acc.DisableInactive(ctx, 1000*time.Hour); return err },
		"must change being asked": func(ctx context.Context) error {
			_, err := acc.Update(ctx, u.ID, UserChange{MustChange: new(true)})
			return err
		},
	}
}

func TestNoChangeFromAnOldCopyUndoesADisableOrAnExpiry(t *testing.T) {
	eachStore(t, func(t *testing.T, one, two *Accounts) {
		ctx := context.Background()
		for what := range changesFromAStaleCopy(one, identity.User{}) {
			stale, err := one.Create(ctx, identity.User{Login: identity.NewID()}, "", nil)
			if err != nil {
				t.Fatal(err)
			}
			at := time.UnixMicro(time.Now().Add(time.Hour).UnixMicro())
			off, err := two.Update(ctx, stale.ID, UserChange{Disabled: new(true), ExpiresAt: &at})
			if err != nil {
				t.Fatal(err)
			}
			if err := changesFromAStaleCopy(one, stale)[what](ctx); err != nil {
				t.Fatalf("%s: %v", what, err)
			}
			got, err := two.Directory.Get(ctx, stale.ID)
			if err != nil {
				t.Fatal(err)
			}
			if !got.Disabled || got.ExpiresAt == nil || !got.ExpiresAt.Equal(at) {
				t.Errorf("%s undid the disable or expiry made after its caller read the user: disabled %v, expires %v", what, got.Disabled, got.ExpiresAt)
			}
			if got.Stamp == stale.Stamp || off.Stamp == stale.Stamp {
				t.Errorf("%s brought back the stamp every ended session carries", what)
			}
		}
	})
}

func TestADisableRacingEveryOtherChangeAlwaysHolds(t *testing.T) {
	eachStore(t, func(t *testing.T, one, two *Accounts) {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		for range 5 {
			u, err := one.Create(ctx, identity.User{Login: identity.NewID()}, "", nil)
			if err != nil {
				t.Fatal(err)
			}
			var wg sync.WaitGroup
			wg.Go(func() {
				if _, err := two.Update(ctx, u.ID, UserChange{Disabled: new(true)}); err != nil {
					t.Error("disable:", err)
				}
			})
			for what, change := range changesFromAStaleCopy(one, u) {
				wg.Go(func() {
					if err := change(ctx); err != nil {
						t.Error(what, err)
					}
				})
			}
			wg.Wait()
			got, err := two.Directory.Get(ctx, u.ID)
			if err != nil || !got.Disabled || !got.MustChange || got.Locale != "vi" || (got.Name != "Ana" && got.Name != "An") {
				t.Fatalf("after the race: disabled %v, must change %v, locale %q, name %q, %v; want every change kept", got.Disabled, got.MustChange, got.Locale, got.Name, err)
			}
		}
	})
}

func TestEnablingClearingAnExpiryAndChangingALoginAreEachAskedOfTheGuard(t *testing.T) {
	s := localSite(t, Options{})
	ana := s.user(t, identity.User{Login: "ana", Disabled: true, ExpiresAt: new(time.Now().Add(time.Hour))}, goodPassword)
	acc := s.srv.Accounts()
	var asked []Action
	refused := errors.New("not yours")
	acc.Guard = func(_ context.Context, _ *Accounts, act Action, _ Target) error {
		asked = append(asked, act)
		if act == ActUpdateUser {
			return nil
		}
		return refused
	}
	ctx, err := acc.Authorize(context.Background(), ActUpdateUser, UserTarget(ana.ID))
	if err != nil {
		t.Fatal(err)
	}
	for want, change := range map[Action][]UserChange{
		ActEnableUser:  {{Disabled: new(false)}, {ExpiresAt: &time.Time{}}, {ExpiresAt: new(time.Now().Add(48 * time.Hour))}},
		ActChangeLogin: {{Login: new("anna")}, {Email: new("ana@corp.example")}},
		ActSetRoles:    {{Roles: &[]string{"viewer"}}},
	} {
		for _, c := range change {
			asked = nil
			if _, err := acc.Update(ctx, ana.ID, c); !errors.Is(err, refused) || !slices.Contains(asked, want) {
				t.Errorf("after users:update was allowed, %s: %v, guard asked %v", want, err, asked)
			}
		}
	}
	if got, _ := s.dir.Get(context.Background(), ana.ID); !got.Disabled || got.ExpiresAt == nil || got.Login != "ana" {
		t.Fatalf("a refused change was made: %+v", got)
	}
}
