package auth

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/memory"
	"github.com/tradalab/scorix/auth/internal/web"
	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
)

func memoryAccounts(t *testing.T) (*web.Accounts, *memory.Teams) {
	t.Helper()
	teams := memory.NewTeams()
	return &web.Accounts{Directory: memory.NewUsers(), Stores: identity.Stores{Teams: teams, Bindings: teams}, AdminRole: "admin"}, teams
}

func as(id string) context.Context {
	return kernel.WithPrincipal(context.Background(), kernel.Principal{Kind: kernel.User, ID: id})
}

func expiring(in time.Duration) web.UserChange {
	return web.UserChange{ExpiresAt: new(time.Now().Add(in))}
}

func TestAnExpiryOnTheLastAdminOrOnYourOwnAccountIsRefused(t *testing.T) {
	acc, _ := memoryAccounts(t)
	ctx := context.Background()
	root, err := acc.Create(ctx, identity.User{Login: "root"}, strongPassword, []string{"admin"})
	if err != nil {
		t.Fatal(err)
	}
	ana, err := acc.Create(ctx, identity.User{Login: "ana"}, strongPassword, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := acc.Update(as(ana.ID), root.ID, expiring(time.Hour)); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("an expiry on the last admin: %v, want ErrLastAdmin", err)
	}
	both := expiring(time.Hour)
	both.Roles = &[]string{"admin", "viewer"}
	if _, err := acc.Update(as(ana.ID), root.ID, both); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("an expiry on the last admin sent with a role change: %v, want ErrLastAdmin", err)
	}
	boss, err := acc.Create(ctx, identity.User{Login: "boss"}, strongPassword, []string{"admin"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := acc.Update(as(root.ID), root.ID, expiring(time.Hour)); !errors.Is(err, ErrSelf) {
		t.Fatalf("an admin putting an expiry on themself: %v, want ErrSelf", err)
	}
	if _, err := acc.Update(as(root.ID), boss.ID, expiring(time.Hour)); err != nil {
		t.Fatalf("an expiry on one of two admins: %v", err)
	}
}

func TestARoleChangeStillChecksTheTextsAndKeepsTheTemporaryPasswordClock(t *testing.T) {
	acc, _ := memoryAccounts(t)
	ctx := context.Background()
	ana, err := acc.Create(ctx, identity.User{Login: "ana"}, strongPassword, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := acc.Update(ctx, ana.ID, web.UserChange{Name: new("Ana\x00"), Roles: &[]string{"viewer"}}); !errors.Is(err, identity.ErrBadText) {
		t.Fatalf("a control character in the name sent with a role change: %v, want ErrBadText", err)
	}
	if _, err := acc.Update(ctx, ana.ID, web.UserChange{MustChange: new(true), Roles: &[]string{"viewer"}}); err != nil {
		t.Fatal(err)
	}
	after, err := acc.Directory.Get(ctx, ana.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !after.MustChangeSince.IsZero() {
		t.Fatalf("must change turned on with a role change started the clock of a temporary password at %v; the user's own password would expire as a temporary one", after.MustChangeSince)
	}
}

func TestAnAdminWithAnyExpiryDoesNotCountAsTheAdminThatRemains(t *testing.T) {
	acc, teams := memoryAccounts(t)
	ctx := context.Background()
	root, err := acc.Create(ctx, identity.User{Login: "root"}, strongPassword, []string{"admin"})
	if err != nil {
		t.Fatal(err)
	}
	ow, err := acc.Create(ctx, identity.User{Login: "ow"}, strongPassword, []string{"admin", "viewer"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := acc.Update(as(root.ID), ow.ID, expiring(30*24*time.Hour)); err != nil {
		t.Fatalf("root putting an expiry on ow while root stays: %v", err)
	}
	if err := acc.Delete(as(ow.ID), root.ID); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("ow, expiring in 30 days, deleting root, the last admin with no expiry: %v, want ErrLastAdmin", err)
	}
	if _, err := acc.Update(as(ow.ID), root.ID, expiring(60*24*time.Hour)); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("ow, expiring, putting an expiry on root in turn: %v, want ErrLastAdmin", err)
	}
	bob, err := acc.Create(ctx, identity.User{Login: "bob"}, strongPassword, []string{"viewer"})
	if err != nil {
		t.Fatal(err)
	}
	if err := teams.Bind(ctx, identity.RoleBinding{SubjectKind: identity.SubjectUser, SubjectID: bob.ID, Role: "admin", Expires: time.Now().Add(30 * 24 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := acc.Delete(as(bob.ID), root.ID); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("bob, holding admin through a binding that expires, deleting root: %v, want ErrLastAdmin", err)
	}
	if u, err := acc.Directory.Get(ctx, root.ID); err != nil || u.ExpiresAt != nil {
		t.Fatalf("root no longer stands as an admin without an expiry: %+v %v", u, err)
	}
}

func TestAnExpiryOnYourOwnAccountIsRefusedWithItsOwnMessage(t *testing.T) {
	acc, _ := memoryAccounts(t)
	ctx := context.Background()
	if _, err := acc.Create(ctx, identity.User{Login: "root"}, strongPassword, []string{"admin"}); err != nil {
		t.Fatal(err)
	}
	ana, err := acc.Create(ctx, identity.User{Login: "ana"}, strongPassword, []string{"admin", "viewer"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = acc.Update(as(ana.ID), ana.ID, expiring(time.Hour))
	f := accountFault(err)
	var fe *fault.Error
	if !errors.As(f, &fe) || fe.Details["reason"] != ReasonSelf || !strings.Contains(fe.Message, "expiry") || strings.Contains(fe.Message, "disable") {
		t.Fatalf("an expiry on your own account: %#v", f)
	}
}

func TestWhenEveryAdminExpiresTheLastWorkingOneStillStays(t *testing.T) {
	acc, _ := memoryAccounts(t)
	ctx := context.Background()
	soon, past := time.Now().Add(30*24*time.Hour), time.Now().Add(-time.Hour)
	ow, err := acc.Create(ctx, identity.User{Login: "ow", ExpiresAt: &soon}, strongPassword, []string{"admin"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := acc.Create(ctx, identity.User{Login: "old", ExpiresAt: &past}, strongPassword, []string{"admin"}); err != nil {
		t.Fatal(err)
	}
	if err := acc.Delete(ctx, ow.ID); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("deleting the only admin who can still sign in: %v, want ErrLastAdmin", err)
	}
}
