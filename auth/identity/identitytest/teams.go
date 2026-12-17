package identitytest

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/authz"
)

// Teams is a backend that keeps teams and role bindings.
type Teams interface {
	identity.TeamStore
	identity.RoleBindingStore
}

// TeamsBackend opens a fresh empty Teams store for each test.
type TeamsBackend struct {
	New func(t *testing.T) Teams
}

// RunTeams runs the teams and role bindings suite against b.
func RunTeams(t *testing.T, b TeamsBackend) {
	tests := map[string]func(*testing.T, Teams){
		"TestATeamComesBackByIDAndName":                       testTeamRoundTrip,
		"TestATeamNameBelongsToOneTeam":                       testTeamTaken,
		"TestAnUnknownTeamIsErrNoTeam":                        testUnknownTeam,
		"TestAManualAddMakesAClaimMemberManual":               testMemberSource,
		"TestDeletingATeamTakesItsMembersAndBindings":         testDeleteTeam,
		"TestSyncClaimTeamsTouchesOnlyClaimMemberships":       testSyncClaim,
		"TestSyncClaimTeamsNeverJoinsAManualTeam":             testSyncSkipsManual,
		"TestARoleIsHeldDirectlyOrThroughATeam":               testRolesOf,
		"TestBindIsIdempotentAndUnbindOfAnUnknownOneIsNil":    testBindIdempotent,
		"TestRemovingAMemberDropsTheRolesItsTeamGave":         testRemoveMemberRoles,
		"TestTeamsAndTeamsOfAreSortedByNameAndMembersByUser":  testTeamOrder,
		"TestMembersRolesAndBindingsSortByteForByte":          testByteOrder,
		"TestAGroupFromOneIdPNeverJoinsAnotherIdPsTeam":       testClaimIssuers,
		"TestAnUntaggedClaimTeamIsTaggedOnlyWhenAdoptionIsOn": testClaimAdopt,
		"TestAnExpiredBindingGivesNoRole":                     testBindingExpiry,
		"TestBindingAgainSetsTheNewExpiry":                    testRebindExpiry,
		"TestSweepingDropsOnlyExpiredBindings":                testSweepBindings,
		"TestHoldersAreEveryLiveBindingOfARole":               testHolders,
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

func mkTeam(t *testing.T, s Teams, id, name string, src identity.TeamSource) identity.Team {
	t.Helper()
	team := identity.Team{ID: id, Name: name, Source: src}
	if err := s.CreateTeam(context.Background(), team); err != nil {
		t.Fatalf("CreateTeam(%s): %v", name, err)
	}
	return team
}

func teamAdd(t *testing.T, s Teams, teamID, userID string, src identity.TeamSource) {
	t.Helper()
	if err := s.AddMember(context.Background(), teamID, userID, src); err != nil {
		t.Fatalf("AddMember(%s, %s): %v", teamID, userID, err)
	}
}

func teamMembers(t *testing.T, s Teams, teamID string) []identity.TeamMember {
	t.Helper()
	ms, err := s.Members(context.Background(), teamID)
	if err != nil {
		t.Fatal(err)
	}
	return ms
}

func teamNames(t *testing.T, s Teams, userID string) []string {
	t.Helper()
	ts, err := s.TeamsOf(context.Background(), userID)
	if err != nil {
		t.Fatal(err)
	}
	out := []string{}
	for _, team := range ts {
		out = append(out, team.Name)
	}
	return out
}

func teamRoles(t *testing.T, s Teams, userID string) []string {
	t.Helper()
	rs, err := s.RolesOf(context.Background(), userID)
	if err != nil {
		t.Fatal(err)
	}
	return append([]string{}, rs...)
}

func testTeamRoundTrip(t *testing.T, s Teams) {
	ctx := context.Background()
	want := mkTeam(t, s, "t1", "ops", identity.TeamManual)
	got, err := s.Team(ctx, "t1")
	if err != nil || got != want {
		t.Fatalf("Team = %+v %v, want %+v", got, err, want)
	}
	got, err = s.TeamByName(ctx, "ops")
	if err != nil || got != want {
		t.Fatalf("TeamByName = %+v %v, want %+v", got, err, want)
	}
}

func testTeamTaken(t *testing.T, s Teams) {
	mkTeam(t, s, "t1", "ops", identity.TeamManual)
	if err := s.CreateTeam(context.Background(), identity.Team{ID: "t2", Name: "ops", Source: identity.TeamManual}); !errors.Is(err, identity.ErrTeamTaken) {
		t.Fatalf("a second team named ops: %v, want ErrTeamTaken", err)
	}
	if err := s.CreateTeam(context.Background(), identity.Team{ID: "t1", Name: "dev", Source: identity.TeamManual}); !errors.Is(err, identity.ErrTeamTaken) {
		t.Fatalf("a second team with id t1: %v, want ErrTeamTaken", err)
	}
}

func testUnknownTeam(t *testing.T, s Teams) {
	ctx := context.Background()
	if _, err := s.Team(ctx, "nope"); !errors.Is(err, identity.ErrNoTeam) {
		t.Errorf("Team: %v", err)
	}
	if _, err := s.TeamByName(ctx, "nope"); !errors.Is(err, identity.ErrNoTeam) {
		t.Errorf("TeamByName: %v", err)
	}
	if err := s.AddMember(ctx, "nope", "ana", identity.TeamManual); !errors.Is(err, identity.ErrNoTeam) {
		t.Errorf("AddMember: %v", err)
	}
	if _, err := s.Members(ctx, "nope"); !errors.Is(err, identity.ErrNoTeam) {
		t.Errorf("Members: %v", err)
	}
	if err := s.DeleteTeam(ctx, "nope"); !errors.Is(err, identity.ErrNoTeam) {
		t.Errorf("DeleteTeam: %v", err)
	}
}

func testMemberSource(t *testing.T, s Teams) {
	mkTeam(t, s, "t1", "ops", identity.TeamClaim)
	teamAdd(t, s, "t1", "ana", identity.TeamClaim)
	teamAdd(t, s, "t1", "ana", identity.TeamManual)
	teamAdd(t, s, "t1", "ana", identity.TeamClaim)
	want := []identity.TeamMember{{TeamID: "t1", UserID: "ana", Source: identity.TeamManual}}
	if got := teamMembers(t, s, "t1"); !reflect.DeepEqual(got, want) {
		t.Fatalf("members = %+v, want %+v", got, want)
	}
}

func testDeleteTeam(t *testing.T, s Teams) {
	ctx := context.Background()
	mkTeam(t, s, "t1", "ops", identity.TeamManual)
	teamAdd(t, s, "t1", "ana", identity.TeamManual)
	if err := s.Bind(ctx, identity.RoleBinding{SubjectKind: identity.SubjectTeam, SubjectID: "t1", Role: "admin"}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteTeam(ctx, "t1"); err != nil {
		t.Fatal(err)
	}
	mkTeam(t, s, "t1", "ops", identity.TeamManual)
	if got := teamMembers(t, s, "t1"); len(got) != 0 {
		t.Errorf("a team made again under the same id has members %+v", got)
	}
	if got := teamRoles(t, s, "ana"); len(got) != 0 {
		t.Errorf("roles after delete = %v", got)
	}
	if bs, err := s.Bindings(ctx, identity.SubjectTeam, "t1"); err != nil || len(bs) != 0 {
		t.Errorf("bindings after delete = %+v %v", bs, err)
	}
}

func testSyncClaim(t *testing.T, s Teams) {
	ctx := context.Background()
	mkTeam(t, s, "m1", "handpicked", identity.TeamManual)
	teamAdd(t, s, "m1", "ana", identity.TeamManual)
	mkTeam(t, s, "c1", "dev", identity.TeamClaim)
	teamAdd(t, s, "c1", "ana", identity.TeamManual)
	if err := s.SyncClaimTeams(ctx, "ana", claim(idpA, "ops", "qa", "")); err != nil {
		t.Fatal(err)
	}
	if got, want := teamNames(t, s, "ana"), []string{"dev", "handpicked", "ops", "qa"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("teams after first sync = %v, want %v", got, want)
	}
	ops, err := s.TeamByName(ctx, "ops")
	if err != nil || ops.Source != identity.TeamClaim || ops.ID == "" {
		t.Fatalf("ops = %+v %v, want a claim team", ops, err)
	}
	if err := s.SyncClaimTeams(ctx, "ana", claim(idpA, "qa")); err != nil {
		t.Fatal(err)
	}
	if got, want := teamNames(t, s, "ana"), []string{"dev", "handpicked", "qa"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("teams after second sync = %v, want %v", got, want)
	}
	if err := s.SyncClaimTeams(ctx, "ana", claim(idpA)); err != nil {
		t.Fatal(err)
	}
	if got, want := teamNames(t, s, "ana"), []string{"dev", "handpicked"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("teams after empty sync = %v, want %v", got, want)
	}
	if _, err := s.TeamByName(ctx, "ops"); err != nil {
		t.Fatalf("an emptied claim team was dropped: %v", err)
	}
}

func testSyncSkipsManual(t *testing.T, s Teams) {
	ctx := context.Background()
	mkTeam(t, s, "m1", "admins", identity.TeamManual)
	if err := s.Bind(ctx, identity.RoleBinding{SubjectKind: identity.SubjectTeam, SubjectID: "m1", Role: "admin"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SyncClaimTeams(ctx, "mallory", claim(idpA, "admins")); err != nil {
		t.Fatal(err)
	}
	if got := teamNames(t, s, "mallory"); len(got) != 0 {
		t.Fatalf("a groups claim joined manual teams %v", got)
	}
	if got := teamRoles(t, s, "mallory"); len(got) != 0 {
		t.Fatalf("a groups claim gave roles %v", got)
	}
}

func testRolesOf(t *testing.T, s Teams) {
	ctx := context.Background()
	mkTeam(t, s, "t1", "ops", identity.TeamManual)
	teamAdd(t, s, "t1", "ana", identity.TeamManual)
	for _, b := range []identity.RoleBinding{
		{SubjectKind: identity.SubjectUser, SubjectID: "ana", Role: "viewer"},
		{SubjectKind: identity.SubjectTeam, SubjectID: "t1", Role: "editor"},
		{SubjectKind: identity.SubjectTeam, SubjectID: "t1", Role: "viewer"},
		{SubjectKind: identity.SubjectUser, SubjectID: "bo", Role: "admin"},
		{SubjectKind: identity.SubjectTeam, SubjectID: "ana", Role: "owner"},
	} {
		if err := s.Bind(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := teamRoles(t, s, "ana"), []string{"editor", "viewer"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("RolesOf(ana) = %v, want %v", got, want)
	}
	bs, err := s.Bindings(ctx, identity.SubjectTeam, "t1")
	want := []identity.RoleBinding{
		{SubjectKind: identity.SubjectTeam, SubjectID: "t1", Role: "editor"},
		{SubjectKind: identity.SubjectTeam, SubjectID: "t1", Role: "viewer"},
	}
	if err != nil || !reflect.DeepEqual(bs, want) {
		t.Fatalf("Bindings(team t1) = %+v %v, want %+v", bs, err, want)
	}
}

func testBindIdempotent(t *testing.T, s Teams) {
	ctx := context.Background()
	b := identity.RoleBinding{SubjectKind: identity.SubjectUser, SubjectID: "ana", Role: "viewer"}
	for range 2 {
		if err := s.Bind(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	if got := teamRoles(t, s, "ana"); !reflect.DeepEqual(got, []string{"viewer"}) {
		t.Fatalf("roles = %v", got)
	}
	for range 2 {
		if err := s.Unbind(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	if got := teamRoles(t, s, "ana"); len(got) != 0 {
		t.Fatalf("roles after unbind = %v", got)
	}
}

func testRemoveMemberRoles(t *testing.T, s Teams) {
	ctx := context.Background()
	mkTeam(t, s, "t1", "ops", identity.TeamManual)
	teamAdd(t, s, "t1", "ana", identity.TeamManual)
	if err := s.Bind(ctx, identity.RoleBinding{SubjectKind: identity.SubjectTeam, SubjectID: "t1", Role: "editor"}); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveMember(ctx, "t1", "ana"); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveMember(ctx, "t1", "ana"); err != nil {
		t.Fatalf("removing a member twice: %v", err)
	}
	if got := teamRoles(t, s, "ana"); len(got) != 0 {
		t.Fatalf("roles = %v", got)
	}
}

func testTeamOrder(t *testing.T, s Teams) {
	ctx := context.Background()
	for _, n := range []string{"qa", "Ops", "dev"} {
		mkTeam(t, s, "id-"+n, n, identity.TeamManual)
		teamAdd(t, s, "id-"+n, "ana", identity.TeamManual)
	}
	teamAdd(t, s, "id-dev", "cy", identity.TeamManual)
	teamAdd(t, s, "id-dev", "bo", identity.TeamClaim)
	all, err := s.Teams(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, team := range all {
		got = append(got, team.Name)
	}
	if want := []string{"Ops", "dev", "qa"}; !reflect.DeepEqual(got, want) || !reflect.DeepEqual(teamNames(t, s, "ana"), want) {
		t.Fatalf("Teams = %v, TeamsOf = %v, want %v", got, teamNames(t, s, "ana"), want)
	}
	var users []string
	for _, m := range teamMembers(t, s, "id-dev") {
		users = append(users, m.UserID)
	}
	if want := []string{"ana", "bo", "cy"}; !reflect.DeepEqual(users, want) {
		t.Fatalf("members = %v, want %v", users, want)
	}
}

func testByteOrder(t *testing.T, s Teams) {
	ctx := context.Background()
	mkTeam(t, s, "t1", "ops", identity.TeamManual)
	for _, u := range []string{"bo", "Cy", "ana"} {
		teamAdd(t, s, "t1", u, identity.TeamManual)
	}
	var users []string
	for _, m := range teamMembers(t, s, "t1") {
		users = append(users, m.UserID)
	}
	want := []string{"Cy", "ana", "bo"}
	if !reflect.DeepEqual(users, want) {
		t.Errorf("members = %v, want %v", users, want)
	}
	for _, r := range []string{"viewer", "Admin", "editor"} {
		if err := s.Bind(ctx, identity.RoleBinding{SubjectKind: identity.SubjectUser, SubjectID: "ana", Role: r}); err != nil {
			t.Fatal(err)
		}
	}
	want = []string{"Admin", "editor", "viewer"}
	if got := teamRoles(t, s, "ana"); !reflect.DeepEqual(got, want) {
		t.Errorf("RolesOf = %v, want %v", got, want)
	}
	bs, err := s.Bindings(ctx, identity.SubjectUser, "ana")
	if err != nil {
		t.Fatal(err)
	}
	var roles []string
	for _, b := range bs {
		roles = append(roles, b.Role)
	}
	if !reflect.DeepEqual(roles, want) {
		t.Errorf("Bindings = %v, want %v", roles, want)
	}
}

const (
	idpA = "https://a.example"
	idpB = "https://b.example"
)

func claim(issuer string, groups ...string) identity.ClaimGroups {
	return identity.ClaimGroups{Issuer: issuer, Groups: groups}
}

func testClaimIssuers(t *testing.T, s Teams) {
	ctx := context.Background()
	if err := s.SyncClaimTeams(ctx, "ana", claim(idpA, "admins")); err != nil {
		t.Fatal(err)
	}
	ts, err := s.TeamsOf(ctx, "ana")
	if err != nil || len(ts) != 1 || ts[0].Issuer != idpA || ts[0].Source != identity.TeamClaim {
		t.Fatalf("TeamsOf(ana) = %+v %v, want one claim team of %s", ts, err, idpA)
	}
	if err := s.Bind(ctx, identity.RoleBinding{SubjectKind: identity.SubjectTeam, SubjectID: ts[0].ID, Role: "admin"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SyncClaimTeams(ctx, "mallory", claim(idpB, "admins")); err != nil {
		t.Fatal(err)
	}
	if got := teamRoles(t, s, "mallory"); len(got) != 0 {
		t.Fatalf("a group of another IdP gave roles %v", got)
	}
	theirs, err := s.TeamsOf(ctx, "mallory")
	if err != nil || len(theirs) != 1 || theirs[0].ID == ts[0].ID || theirs[0].Issuer != idpB {
		t.Fatalf("TeamsOf(mallory) = %+v %v, want a team of its own IdP", theirs, err)
	}
	if err := s.SyncClaimTeams(ctx, "ana", claim(idpB)); err != nil {
		t.Fatal(err)
	}
	if got := teamRoles(t, s, "ana"); !reflect.DeepEqual(got, []string{"admin"}) {
		t.Fatalf("a sign-in at another IdP dropped the first IdP's team: roles %v", got)
	}
}

func testClaimAdopt(t *testing.T, s Teams) {
	ctx := context.Background()
	mkTeam(t, s, "old", "ops", identity.TeamClaim)
	if err := s.Bind(ctx, identity.RoleBinding{SubjectKind: identity.SubjectTeam, SubjectID: "old", Role: "editor"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SyncClaimTeams(ctx, "bo", claim(idpB, "ops")); err != nil {
		t.Fatal(err)
	}
	if got := teamRoles(t, s, "bo"); len(got) != 0 {
		t.Fatalf("an untagged team was joined without adoption: roles %v", got)
	}
	if old, err := s.Team(ctx, "old"); err != nil || old.Issuer != "" {
		t.Fatalf("old = %+v %v, want it still untagged", old, err)
	}
	adopt := claim(idpA, "ops")
	adopt.AdoptUntagged = true
	if err := s.SyncClaimTeams(ctx, "ana", adopt); err != nil {
		t.Fatal(err)
	}
	if old, err := s.Team(ctx, "old"); err != nil || old.Issuer != idpA {
		t.Fatalf("old = %+v %v, want it tagged %s", old, err, idpA)
	}
	if got := teamRoles(t, s, "ana"); !reflect.DeepEqual(got, []string{"editor"}) {
		t.Fatalf("roles of the adopted team = %v, want editor", got)
	}
}

func testBindingExpiry(t *testing.T, s Teams) {
	ctx := context.Background()
	mkTeam(t, s, "t1", "ops", identity.TeamManual)
	teamAdd(t, s, "t1", "ana", identity.TeamManual)
	later := time.Now().Add(time.Hour).Truncate(time.Microsecond)
	for _, b := range []identity.RoleBinding{
		{SubjectKind: identity.SubjectUser, SubjectID: "ana", Role: "viewer", Expires: time.Now().Add(-time.Second)},
		{SubjectKind: identity.SubjectTeam, SubjectID: "t1", Role: "editor", Expires: time.Now().Add(-time.Second)},
		{SubjectKind: identity.SubjectUser, SubjectID: "ana", Role: "auditor", Expires: later},
	} {
		if err := s.Bind(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	if got := teamRoles(t, s, "ana"); !reflect.DeepEqual(got, []string{"auditor"}) {
		t.Fatalf("RolesOf = %v, want only the binding that has not expired", got)
	}
	bs, err := s.Bindings(ctx, identity.SubjectUser, "ana")
	if err != nil || len(bs) != 1 || bs[0].Role != "auditor" || !bs[0].Expires.Equal(later) {
		t.Fatalf("Bindings = %+v %v, want auditor until %v", bs, err, later)
	}
	if bs, err := s.Bindings(ctx, identity.SubjectTeam, "t1"); err != nil || len(bs) != 0 {
		t.Fatalf("team bindings = %+v %v, want none", bs, err)
	}
}

func testRebindExpiry(t *testing.T, s Teams) {
	ctx := context.Background()
	b := identity.RoleBinding{SubjectKind: identity.SubjectUser, SubjectID: "ana", Role: "viewer", Expires: time.Now().Add(-time.Second)}
	if err := s.Bind(ctx, b); err != nil {
		t.Fatal(err)
	}
	b.Expires = time.Time{}
	if err := s.Bind(ctx, b); err != nil {
		t.Fatal(err)
	}
	if got := teamRoles(t, s, "ana"); !reflect.DeepEqual(got, []string{"viewer"}) {
		t.Fatalf("roles = %v, want viewer for good", got)
	}
}

func testSweepBindings(t *testing.T, s Teams) {
	sw, ok := s.(authz.Sweeper)
	if !ok {
		t.Skip("the store does not sweep")
	}
	ctx := context.Background()
	now := time.Now()
	for _, b := range []identity.RoleBinding{
		{SubjectKind: identity.SubjectUser, SubjectID: "ana", Role: "viewer", Expires: now.Add(-time.Minute)},
		{SubjectKind: identity.SubjectUser, SubjectID: "ana", Role: "editor", Expires: now.Add(time.Hour)},
		{SubjectKind: identity.SubjectUser, SubjectID: "ana", Role: "owner"},
	} {
		if err := s.Bind(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := sw.SweepExpired(ctx, now); err != nil || n != 1 {
		t.Fatalf("SweepExpired = %d %v, want 1", n, err)
	}
	if n, err := sw.SweepExpired(ctx, now); err != nil || n != 0 {
		t.Fatalf("a second sweep = %d %v, want 0", n, err)
	}
	if got := teamRoles(t, s, "ana"); !reflect.DeepEqual(got, []string{"editor", "owner"}) {
		t.Fatalf("roles = %v", got)
	}
}

func testHolders(t *testing.T, s Teams) {
	ctx := context.Background()
	now := time.Now()
	for _, b := range []identity.RoleBinding{
		{SubjectKind: identity.SubjectUser, SubjectID: "bo", Role: "admin"},
		{SubjectKind: identity.SubjectTeam, SubjectID: "ops", Role: "admin"},
		{SubjectKind: identity.SubjectUser, SubjectID: "ana", Role: "admin"},
		{SubjectKind: identity.SubjectUser, SubjectID: "cy", Role: "admin", Expires: now.Add(-time.Minute)},
		{SubjectKind: identity.SubjectUser, SubjectID: "dee", Role: "viewer"},
	} {
		if err := s.Bind(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.Holders(ctx, "admin")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, b := range got {
		if b.Role != "admin" {
			t.Fatalf("Holders gave %+v", b)
		}
		names = append(names, string(b.SubjectKind)+":"+b.SubjectID)
	}
	if !slices.Equal(names, []string{"team:ops", "user:ana", "user:bo"}) {
		t.Fatalf("Holders = %v", names)
	}
}
