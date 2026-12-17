package identitytest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/memory"
	"github.com/tradalab/scorix/kernel"
)

// Users is a backend that keeps users, credentials, invites, reset links and sign-in times.
type Users interface {
	identity.AccountStore
}

// UsersBackend opens a fresh empty Users store for each test.
type UsersBackend struct {
	New func(t *testing.T) Users
}

// RunUsers runs the users, credentials and invites suite against b.
func RunUsers(t *testing.T, b UsersBackend) {
	tests := map[string]func(*testing.T, Users){
		"TestAStoredUserComesBackWhole":                    testUserRoundTrip,
		"TestAnUnknownUserIsErrNoUser":                     testUnknownUser,
		"TestALoginBelongsToOneUser":                       testLoginTaken,
		"TestASourceSubjectBelongsToOneUser":               testSources,
		"TestListPagesInLoginOrderWithACursor":             testListPages,
		"TestListFiltersByLoginOrEmailPrefixAndDisabled":   testListFilter,
		"TestAForgedCursorIsRefused":                       testBadCursor,
		"TestACursorThatIsNotTextIsRefused":                testCursorNotText,
		"TestDeletingAUserTakesItsLinksAndPassword":        testDeleteUser,
		"TestAPasswordIsKeptPerUser":                       testPassword,
		"TestFailuresCountUntilCleared":                    testThrottleStore,
		"TestAnInviteCannotBeUsedTwiceOrAfterItExpires":    testInviteOnce,
		"TestSweepInvitesDropsUsedAndExpiredOnes":          testSweepInvites,
		"TestADisabledOrDeletedUserLosesItsSessions":       testStampsEnd,
		"TestAProfileAndAnExpiryComeBackWhole":             testProfileRoundTrip,
		"TestOnlyASignInMovesLastSignIn":                   testLastSignIn,
		"TestAResetLinkWorksOnceAndOnlyBeforeItExpires":    testResetOnce,
		"TestDroppingResetsEndsEveryLinkOfOneUser":         testDropResets,
		"TestAnExpiredUserLosesItsSessions":                testExpiredStampsEnd,
		"TestADeletedUsersLinksBecomeTombstones":           testTombstones,
		"TestInvitesListsOnlyLiveOnesAndDropInviteEndsOne": testInviteList,
		"TestClaimRolesMoveOnlyThroughSetClaimRoles":       testClaimRoles,
		"TestConcurrentEditsOfOneUserLoseNoChange":         testConcurrentEdits,
		"TestAReHashNeverUndoesANewerPassword":             testRehash,
	}
	names := make([]string, 0, len(tests))
	for name := range tests {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		t.Run(name, func(t *testing.T) { tests[name](t, b.New(t)) })
	}
}

func user(login string) identity.User {
	return identity.User{
		ID:      "id-" + login,
		Login:   login,
		Name:    "Name " + login,
		Email:   login + "@example.com",
		Kind:    identity.Person,
		Source:  "local",
		Stamp:   "stamp-" + login,
		Created: t0,
		Updated: t0.Add(time.Second),
	}
}

func create(t *testing.T, s Users, users ...identity.User) {
	t.Helper()
	for _, u := range users {
		if err := s.Create(context.Background(), u); err != nil {
			t.Fatalf("Create(%s): %v", u.Login, err)
		}
	}
}

func sameUser(t *testing.T, got, want identity.User) {
	t.Helper()
	ga, _ := json.Marshal(got.Attributes)
	wa, _ := json.Marshal(want.Attributes)
	g, w := got, want
	g.Attributes, w.Attributes = nil, nil
	g.Created, g.Updated, w.Created, w.Updated = time.Time{}, time.Time{}, time.Time{}, time.Time{}
	g.LastSignIn, w.LastSignIn, g.ExpiresAt, w.ExpiresAt = time.Time{}, time.Time{}, nil, nil
	switch {
	case (got.ExpiresAt == nil) != (want.ExpiresAt == nil),
		got.ExpiresAt != nil && !got.ExpiresAt.Equal(*want.ExpiresAt):
		t.Errorf("expires at = %v, want %v", got.ExpiresAt, want.ExpiresAt)
	case !got.LastSignIn.Equal(want.LastSignIn):
		t.Errorf("last sign-in = %v, want %v", got.LastSignIn, want.LastSignIn)
	case !reflect.DeepEqual(g, w):
		t.Errorf("user = %+v, want %+v", got, want)
	case string(ga) != string(wa):
		t.Errorf("attributes = %s, want %s", ga, wa)
	case !got.Created.Equal(want.Created), !got.Updated.Equal(want.Updated):
		t.Errorf("times = %v %v, want %v %v", got.Created, got.Updated, want.Created, want.Updated)
	}
}

func logins(users []identity.User) []string {
	out := make([]string, 0, len(users))
	for _, u := range users {
		out = append(out, u.Login)
	}
	return out
}

func testUserRoundTrip(t *testing.T, s Users) {
	ctx := context.Background()
	u := user("ana")
	u.Kind, u.Disabled, u.MustChange, u.Source = identity.Service, true, true, "oidc:https://idp.example"
	u.ShortPassword, u.Owner, u.Pending = true, "id-root", true
	u.Attributes = map[string]any{"dept": "ops", "level": 3.0, "tags": []any{"a", "b"}, "nested": map[string]any{"x": true}}
	create(t, s, u)
	got, err := s.Get(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	sameUser(t, got, u)
	got, err = s.ByLogin(ctx, "ana")
	if err != nil {
		t.Fatal(err)
	}
	sameUser(t, got, u)
	u.Name, u.Email, u.Disabled, u.Stamp, u.Attributes, u.Pending = "Ana N", "ana@corp.example", false, "stamp-2", nil, false
	u.Updated = t0.Add(time.Hour)
	if err := s.Update(ctx, u); err != nil {
		t.Fatal(err)
	}
	got, _ = s.Get(ctx, u.ID)
	sameUser(t, got, u)
	if n, err := s.Count(ctx); err != nil || n != 1 {
		t.Fatalf("Count = %d %v, want 1", n, err)
	}
}

func testUnknownUser(t *testing.T, s Users) {
	ctx := context.Background()
	if _, err := s.Get(ctx, "nobody"); !errors.Is(err, identity.ErrNoUser) {
		t.Errorf("Get = %v, want ErrNoUser", err)
	}
	if _, err := s.ByLogin(ctx, "nobody"); !errors.Is(err, identity.ErrNoUser) {
		t.Errorf("ByLogin = %v, want ErrNoUser", err)
	}
	if _, err := s.BySource(ctx, "oidc:x", "sub"); !errors.Is(err, identity.ErrNoUser) {
		t.Errorf("BySource = %v, want ErrNoUser", err)
	}
	if err := s.Update(ctx, user("nobody")); !errors.Is(err, identity.ErrNoUser) {
		t.Errorf("Update = %v, want ErrNoUser", err)
	}
	if err := s.Delete(ctx, "nobody"); !errors.Is(err, identity.ErrNoUser) {
		t.Errorf("Delete = %v, want ErrNoUser", err)
	}
	if err := s.Link(ctx, "nobody", "oidc:x", "sub"); !errors.Is(err, identity.ErrNoUser) {
		t.Errorf("Link = %v, want ErrNoUser", err)
	}
	if n, err := s.Count(ctx); err != nil || n != 0 {
		t.Errorf("Count = %d %v, want 0", n, err)
	}
}

func testLoginTaken(t *testing.T, s Users) {
	ctx := context.Background()
	create(t, s, user("ana"), user("bo"))
	twin := user("ana")
	twin.ID = "id-other"
	if err := s.Create(ctx, twin); !errors.Is(err, identity.ErrLoginTaken) {
		t.Fatalf("Create(taken login) = %v, want ErrLoginTaken", err)
	}
	bo := user("bo")
	bo.Login = "ana"
	if err := s.Update(ctx, bo); !errors.Is(err, identity.ErrLoginTaken) {
		t.Fatalf("Update(to taken login) = %v, want ErrLoginTaken", err)
	}
	if got, _ := s.Get(ctx, "id-bo"); got.Login != "bo" {
		t.Fatalf("a refused Update changed the login to %q", got.Login)
	}
	if err := s.Create(ctx, user("ana")); err == nil || errors.Is(err, identity.ErrNoUser) {
		t.Fatalf("Create(same id) = %v, want an error", err)
	}
	if err := s.Create(ctx, user("Ana")); err != nil {
		t.Fatalf("Create(Ana beside ana) = %v: logins compare as given", err)
	}
}

func testSources(t *testing.T, s Users) {
	ctx := context.Background()
	create(t, s, user("ana"), user("bo"))
	for _, l := range [][2]string{{"oidc:https://a", "s1"}, {"oidc:https://b", "s1"}, {"proxy", "ana"}} {
		if err := s.Link(ctx, "id-ana", l[0], l[1]); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Link(ctx, "id-ana", "oidc:https://a", "s1"); err != nil {
		t.Fatalf("Link again to the same user = %v, want nil", err)
	}
	if err := s.Link(ctx, "id-bo", "oidc:https://a", "s1"); !errors.Is(err, identity.ErrSourceTaken) {
		t.Fatalf("Link to another user = %v, want ErrSourceTaken", err)
	}
	for _, l := range [][2]string{{"oidc:https://a", "s1"}, {"oidc:https://b", "s1"}, {"proxy", "ana"}} {
		got, err := s.BySource(ctx, l[0], l[1])
		if err != nil || got.ID != "id-ana" {
			t.Fatalf("BySource(%v) = %q %v, want id-ana", l, got.ID, err)
		}
	}
	if err := s.Unlink(ctx, "oidc:https://a", "s1"); err != nil {
		t.Fatal(err)
	}
	if err := s.Unlink(ctx, "oidc:https://a", "s1"); err != nil {
		t.Fatalf("Unlink of an unlinked pair = %v, want nil", err)
	}
	if _, err := s.BySource(ctx, "oidc:https://a", "s1"); !errors.Is(err, identity.ErrNoUser) {
		t.Fatalf("BySource after Unlink = %v, want ErrNoUser", err)
	}
	if err := s.Link(ctx, "id-bo", "oidc:https://a", "s1"); err != nil {
		t.Fatalf("Link after Unlink = %v, want nil", err)
	}
}

func testListPages(t *testing.T, s Users) {
	ctx := context.Background()
	all := []string{"Zed", "ana", "ana.b", "bo", "cy", "dan", "ed"}
	for _, l := range slices.Backward(all) {
		create(t, s, user(l))
	}
	var got []string
	cursor := ""
	for page := 0; ; page++ {
		users, next, err := s.List(ctx, identity.UserQuery{Limit: 3, Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		if len(users) > 3 {
			t.Fatalf("page %d has %d users, limit 3", page, len(users))
		}
		got = append(got, logins(users)...)
		if next == "" {
			break
		}
		if page > len(all) {
			t.Fatal("List never ends")
		}
		cursor = next
	}
	if !slices.Equal(got, all) {
		t.Fatalf("pages = %v, want %v in byte order", got, all)
	}
	users, next, err := s.List(ctx, identity.UserQuery{Limit: 7})
	if err != nil || len(users) != 7 || next != "" {
		t.Fatalf("one exact page = %d users next %q %v, want 7 and no next", len(users), next, err)
	}
}

func testListFilter(t *testing.T, s Users) {
	ctx := context.Background()
	off := user("anh")
	off.Disabled = true
	mail := user("zoe")
	mail.Email = "ana.alias@example.com"
	create(t, s, user("ana"), user("bo"), off, mail, user("Ana"))
	yes, no := true, false
	for _, c := range []struct {
		q    identity.UserQuery
		want []string
	}{
		{identity.UserQuery{Prefix: "an"}, []string{"ana", "anh", "zoe"}},
		{identity.UserQuery{Prefix: "an", Disabled: &no}, []string{"ana", "zoe"}},
		{identity.UserQuery{Disabled: &yes}, []string{"anh"}},
		{identity.UserQuery{Prefix: "An"}, []string{"Ana"}},
		{identity.UserQuery{Prefix: "a%"}, []string{}},
		{identity.UserQuery{Prefix: "bo@"}, []string{"bo"}},
	} {
		users, _, err := s.List(ctx, c.q)
		if err != nil {
			t.Fatal(err)
		}
		if got := logins(users); !slices.Equal(got, c.want) {
			t.Errorf("List(%+v) = %v, want %v", c.q, got, c.want)
		}
	}
}

func testBadCursor(t *testing.T, s Users) {
	if _, _, err := s.List(context.Background(), identity.UserQuery{Cursor: "%%%"}); !errors.Is(err, identity.ErrBadCursor) {
		t.Fatalf("List(forged cursor) = %v, want ErrBadCursor", err)
	}
}

func testCursorNotText(t *testing.T, s Users) {
	create(t, s, user("ana"))
	for _, after := range []string{"\xff\xfe", "a\x00b"} {
		c := identity.CursorAfter(after)
		if _, _, err := s.List(context.Background(), identity.UserQuery{Cursor: c}); !errors.Is(err, identity.ErrBadCursor) {
			t.Errorf("List(cursor after %q) = %v, want ErrBadCursor", after, err)
		}
	}
}

func testDeleteUser(t *testing.T, s Users) {
	ctx := context.Background()
	create(t, s, user("ana"), user("bo"))
	if err := s.Link(ctx, "id-ana", "proxy", "ana"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetPassword(ctx, "id-ana", "$argon2id$x"); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, "id-ana"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(ctx, "id-ana"); !errors.Is(err, identity.ErrNoUser) {
		t.Fatalf("Get after Delete = %v", err)
	}
	if _, err := s.Password(ctx, "id-ana"); !errors.Is(err, identity.ErrNoPassword) {
		t.Fatalf("Password after Delete = %v, want ErrNoPassword", err)
	}
	if err := s.Link(ctx, "id-bo", "proxy", "ana"); err != nil {
		t.Fatalf("the deleted user's link is still there: %v", err)
	}
	if n, _ := s.Count(ctx); n != 1 {
		t.Fatalf("Count = %d, want 1", n)
	}
}

func testPassword(t *testing.T, s Users) {
	ctx := context.Background()
	create(t, s, user("ana"), user("bo"))
	if _, err := s.Password(ctx, "id-ana"); !errors.Is(err, identity.ErrNoPassword) {
		t.Fatalf("Password before set = %v, want ErrNoPassword", err)
	}
	for _, phc := range []string{"$argon2id$v=19$one", "$argon2id$v=19$two"} {
		if err := s.SetPassword(ctx, "id-ana", phc); err != nil {
			t.Fatal(err)
		}
		if got, err := s.Password(ctx, "id-ana"); err != nil || got != phc {
			t.Fatalf("Password = %q %v, want %q", got, err, phc)
		}
	}
	if _, err := s.Password(ctx, "id-bo"); !errors.Is(err, identity.ErrNoPassword) {
		t.Fatalf("another user's Password = %v, want ErrNoPassword", err)
	}
}

func testThrottleStore(t *testing.T, s Users) {
	ctx := context.Background()
	k := identity.AccountKey("ana")
	if th, err := s.Throttle(ctx, k); err != nil || th.Fails != 0 || !th.First.IsZero() {
		t.Fatalf("Throttle(new key) = %+v %v, want zero", th, err)
	}
	for i := range 3 {
		if err := s.Fail(ctx, k, t0.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	th, err := s.Throttle(ctx, k)
	if err != nil || th.Fails != 3 || !th.First.Equal(t0) || !th.Last.Equal(t0.Add(2*time.Minute)) {
		t.Fatalf("Throttle = %+v %v, want 3 fails from t0 to t0+2m", th, err)
	}
	if other, _ := s.Throttle(ctx, identity.IPKey("203.0.113.7")); other.Fails != 0 {
		t.Fatalf("another key has %d fails", other.Fails)
	}
	if err := s.Clear(ctx, k); err != nil {
		t.Fatal(err)
	}
	if th, _ := s.Throttle(ctx, k); th.Fails != 0 {
		t.Fatalf("fails after Clear = %d", th.Fails)
	}
}

func invite(n byte, expires time.Time) identity.Invite {
	return identity.Invite{TokenHash: id(n), Login: fmt.Sprintf("new%d", n), Roles: []string{"editor", "viewer"}, Expires: expires}
}

func testInviteOnce(t *testing.T, s Users) {
	ctx := context.Background()
	want := invite(1, t0.Add(72*time.Hour))
	if err := s.PutInvite(ctx, want); err != nil {
		t.Fatal(err)
	}
	if err := s.PutInvite(ctx, invite(2, t0.Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	got, err := s.ConsumeInvite(ctx, id(1), t0)
	if err != nil {
		t.Fatal(err)
	}
	if got.Login != want.Login || !slices.Equal(got.Roles, want.Roles) || !got.Expires.Equal(want.Expires) || !got.Used.Equal(t0) {
		t.Fatalf("invite = %+v, want %+v used at %v", got, want, t0)
	}
	if _, err := s.ConsumeInvite(ctx, id(1), t0); !errors.Is(err, identity.ErrNoInvite) {
		t.Fatalf("second ConsumeInvite = %v, want ErrNoInvite", err)
	}
	if _, err := s.ConsumeInvite(ctx, id(2), t0.Add(time.Hour)); !errors.Is(err, identity.ErrNoInvite) {
		t.Fatalf("ConsumeInvite at expiry = %v, want ErrNoInvite", err)
	}
	if _, err := s.ConsumeInvite(ctx, id(3), t0); !errors.Is(err, identity.ErrNoInvite) {
		t.Fatalf("ConsumeInvite(unknown) = %v, want ErrNoInvite", err)
	}
}

func testSweepInvites(t *testing.T, s Users) {
	ctx := context.Background()
	for n, exp := range map[byte]time.Time{1: t0.Add(time.Hour), 2: t0.Add(-time.Hour), 3: t0.Add(time.Hour)} {
		if err := s.PutInvite(ctx, invite(n, exp)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.ConsumeInvite(ctx, id(3), t0); err != nil {
		t.Fatal(err)
	}
	if n, err := s.SweepInvites(ctx, t0); err != nil || n != 2 {
		t.Fatalf("SweepInvites = %d %v, want 2", n, err)
	}
	if _, err := s.ConsumeInvite(ctx, id(1), t0); err != nil {
		t.Fatalf("the live invite was swept: %v", err)
	}
}

func testStampsEnd(t *testing.T, s Users) {
	ctx := context.Background()
	c := &clock{now: t0}
	create(t, s, user("ana"), user("bo"))
	stamps := &identity.UserStamps{Users: s, Now: c.Now}
	ss := sessions(memory.NewSessions(), c)
	ss.Stamps = stamps
	pa := kernel.Principal{Kind: kernel.User, ID: "id-ana"}
	pb := kernel.Principal{Kind: kernel.User, ID: "id-bo"}
	a, err := ss.Start(ctx, identity.Session{Principal: pa})
	if err != nil {
		t.Fatal(err)
	}
	b, err := ss.Start(ctx, identity.Session{Principal: pb})
	if err != nil {
		t.Fatal(err)
	}
	ana := user("ana")
	ana.Disabled = true
	if err := s.Update(ctx, ana); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, "id-bo"); err != nil {
		t.Fatal(err)
	}
	if _, err := ss.Get(ctx, a); err != nil {
		t.Fatalf("within the stamp cache the session still holds: %v", err)
	}
	c.Add(31 * time.Second)
	for _, secret := range []string{a, b} {
		if _, err := ss.Get(ctx, secret); !errors.Is(err, identity.ErrNoSession) || !errors.Is(err, identity.ErrUserGone) {
			t.Fatalf("Get after disable/delete = %v, want ErrUserGone wrapping ErrNoSession", err)
		}
	}
	if _, err := ss.Start(ctx, identity.Session{Principal: pa}); !errors.Is(err, identity.ErrUserGone) {
		t.Fatalf("Start for a disabled user = %v, want ErrUserGone", err)
	}
	if got, err := stamps.Stamp(ctx, kernel.Principal{Kind: kernel.Agent, ID: "x"}); err != nil || got != "" {
		t.Fatalf("Stamp(agent) = %q %v, want empty", got, err)
	}
}

func testTombstones(t *testing.T, s Users) {
	ctx := context.Background()
	create(t, s, user("ana"), user("bo"))
	if err := s.Link(ctx, "id-ana", "oidc:https://b", "s2"); err != nil {
		t.Fatal(err)
	}
	if err := s.Link(ctx, "id-ana", "oidc:https://a", "s1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Tombstone(ctx, "oidc:https://a", "s1"); !errors.Is(err, identity.ErrNoTombstone) {
		t.Fatalf("Tombstone of a live link = %v, want ErrNoTombstone", err)
	}
	if err := s.Delete(ctx, "id-ana"); err != nil {
		t.Fatal(err)
	}
	got, err := s.Tombstone(ctx, "oidc:https://a", "s1")
	if err != nil || got.UserID != "id-ana" || got.Login != "ana" || got.Deleted.IsZero() {
		t.Fatalf("Tombstone = %+v %v", got, err)
	}
	all, err := s.Tombstones(ctx)
	if err != nil || len(all) != 2 || all[0].Source != "oidc:https://a" || all[1].Subject != "s2" {
		t.Fatalf("Tombstones = %+v %v", all, err)
	}
	if err := s.Delete(ctx, "id-bo"); err != nil {
		t.Fatal(err)
	}
	if all, _ := s.Tombstones(ctx); len(all) != 2 {
		t.Fatalf("a user without links left tombstones: %+v", all)
	}
	if err := s.LiftTombstone(ctx, "oidc:https://a", "s1"); err != nil {
		t.Fatal(err)
	}
	if err := s.LiftTombstone(ctx, "oidc:https://a", "s1"); !errors.Is(err, identity.ErrNoTombstone) {
		t.Fatalf("lifting twice = %v, want ErrNoTombstone", err)
	}
}

func testInviteList(t *testing.T, s Users) {
	ctx := context.Background()
	for _, inv := range []identity.Invite{invite(1, t0.Add(72*time.Hour)), invite(2, t0.Add(time.Hour)), invite(3, t0.Add(-time.Hour)), invite(4, t0.Add(2*time.Hour))} {
		if err := s.PutInvite(ctx, inv); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.ConsumeInvite(ctx, id(4), t0); err != nil {
		t.Fatal(err)
	}
	got, err := s.Invites(ctx, t0)
	if err != nil || len(got) != 2 || got[0].TokenHash != id(2) || got[1].TokenHash != id(1) || !slices.Equal(got[1].Roles, invite(1, t0).Roles) {
		t.Fatalf("Invites = %+v %v, want 2 then 1", got, err)
	}
	if err := s.DropInvite(ctx, id(2)); err != nil {
		t.Fatal(err)
	}
	if err := s.DropInvite(ctx, id(2)); !errors.Is(err, identity.ErrNoInvite) {
		t.Fatalf("dropping twice = %v, want ErrNoInvite", err)
	}
	if _, err := s.ConsumeInvite(ctx, id(2), t0); !errors.Is(err, identity.ErrNoInvite) {
		t.Fatalf("a dropped invite was consumed: %v", err)
	}
}

func testClaimRoles(t *testing.T, s Users) {
	rec, ok := s.(identity.ClaimRoleRecorder)
	if !ok {
		t.Skip("this store records no claim roles")
	}
	ctx := context.Background()
	u := user("ana")
	create(t, s, u)
	if got, _ := s.Get(ctx, u.ID); got.ClaimRoles != nil {
		t.Fatalf("claim roles before any sign-in = %#v, want nil", got.ClaimRoles)
	}
	if err := rec.SetClaimRoles(ctx, u.ID, []string{}); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Get(ctx, u.ID); got.ClaimRoles == nil || len(got.ClaimRoles) != 0 {
		t.Fatalf("claim roles after a sign-in mapping none = %#v, want empty and not nil", got.ClaimRoles)
	}
	if err := rec.SetClaimRoles(ctx, u.ID, []string{"admin"}); err != nil {
		t.Fatal(err)
	}
	u.Name = "Ana N"
	if err := s.Update(ctx, u); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Get(ctx, u.ID); !slices.Equal(got.ClaimRoles, []string{"admin"}) {
		t.Fatalf("claim roles after Update = %#v, want [admin] kept", got.ClaimRoles)
	}
}
