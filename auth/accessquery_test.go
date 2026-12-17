package auth

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tradalab/scorix/app"
	"github.com/tradalab/scorix/auth/authz/local"
	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/internal/web"
	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/internal/ipc"
	"github.com/tradalab/scorix/kernel"
)

var docRoles = []authz.Role{
	{Name: "viewer", Permissions: []string{"doc.read"}},
	{Name: "editor", Permissions: []string{"doc.read", "doc.write"}},
	{Name: "owner", Permissions: []string{"doc.read", "doc.write", "doc.share"}},
	{Name: "finder", Permissions: []string{app.PermDirectoryRead}},
	{Name: "admin", Permissions: []string{app.PermUsersManage, app.PermRolesGrant}},
}

func docApp(t *testing.T, z app.Authz) userApp {
	t.Helper()
	z.Roles, z.Superuser = docRoles, "admin"
	return bootWith(t, filepath.Join(t.TempDir(), "app.db"), app.Options{Authz: z}, func(a *appAuth) {
		for _, perm := range []string{"doc.read", "doc.write", "doc.share"} {
			name := "app:" + perm
			a.Command(name, func(context.Context, json.RawMessage, ipc.Stream) (any, error) { return nil, nil })
			a.Rule(name, kernel.Rule{Permission: perm, Effect: kernel.EffectReadonly})
		}
	})
}

func strs(v any) []string {
	out := []string{}
	for _, s := range v.([]any) {
		out = append(out, s.(string))
	}
	return out
}

func TestMeListsWhatTheCallerMayDo(t *testing.T) {
	u := docApp(t, app.Authz{})
	root := u.admin(t, "root")
	ana, asAna := u.person(t, "ana", "viewer")
	me, err := u.call(asAna, "sys:auth:me", nil)
	if err != nil || me["permissionsKnown"] != true || !slices.Equal(strs(me["permissions"]), []string{"doc.read"}) {
		t.Fatalf("a viewer's me = %v, %v", me, err)
	}
	team, err := u.call(root, "sys:auth:teams:create", map[string]any{"name": "writers"})
	if err != nil {
		t.Fatal(err)
	}
	for name, req := range map[string]map[string]any{
		"sys:auth:bindings:grant":  {"subjectKind": "team", "subjectId": team["id"], "role": "editor"},
		"sys:auth:teams:addMember": {"teamId": team["id"], "userId": ana.ID},
	} {
		if _, err := u.call(root, name, req); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if me, _ = u.call(asAna, "sys:auth:me", nil); !slices.Equal(strs(me["permissions"]), []string{"doc.read", "doc.write"}) {
		t.Fatalf("a role held through a team is missing: %v", me["permissions"])
	}
	declared := u.declaredPermissions()
	if !slices.Contains(declared, app.PermRolesGrant) || !slices.Contains(declared, "doc.share") {
		t.Fatalf("declared = %v", declared)
	}
	if me, _ = u.call(root, "sys:auth:me", nil); !slices.Equal(strs(me["permissions"]), declared) {
		t.Fatalf("the superuser's me = %v, want %v", me["permissions"], declared)
	}
	if me, _ = u.call(caller(context.Background(), kernel.ViaIPC, app.LocalPrincipal()), "sys:auth:me", nil); !slices.Equal(strs(me["permissions"]), declared) {
		t.Fatalf("the person at the device sees %v, want %v", me["permissions"], declared)
	}

	t.Setenv("SCORIX_WEB_LOCAL", "")
	remoteOnly, err := newApp(app.Options{URL: "scorix://app/index.html", Authz: app.Authz{Engine: denyEngine{}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := remoteOnly.startAuthz(false); err != nil {
		t.Fatal(err)
	}
	raw, err := remoteOnly.invoke(remote("bo"), "sys:auth:me", nil)
	if err != nil {
		t.Fatal(err)
	}
	if s := string(raw); !strings.Contains(s, `"permissions":[]`) || !strings.Contains(s, `"permissionsKnown":false`) {
		t.Fatalf("an engine that cannot list permissions answered %s", s)
	}
}

func TestCanAnswersPerResourceForAnySignedInCaller(t *testing.T) {
	u := docApp(t, app.Authz{})
	root := u.admin(t, "root")
	ana, asAna := u.person(t, "ana")
	if _, err := u.call(root, "sys:auth:grants:grant", map[string]any{"subjectKind": "user", "subjectId": ana.ID, "role": "viewer", "resourceType": "doc", "resourceId": "1"}); err != nil {
		t.Fatal(err)
	}
	got, err := u.call(asAna, "sys:auth:can", map[string]any{"checks": []map[string]string{
		{"permission": "doc.read", "resourceType": "doc", "resourceId": "1"},
		{"permission": "doc.read", "resourceType": "doc", "resourceId": "2"},
		{"permission": "doc.write", "resourceType": "doc", "resourceId": "1"},
		{"permission": "doc.read"},
	}})
	if err != nil {
		t.Fatalf("a signed-in caller with no role cannot ask: %v", err)
	}
	if res := got["results"].([]any); len(res) != 4 || res[0] != true || res[1] != false || res[2] != false || res[3] != false {
		t.Fatalf("results = %v", res)
	}
	if got, _ = u.call(root, "sys:auth:can", map[string]any{"checks": []map[string]string{{"permission": "doc.share", "resourceType": "doc", "resourceId": "9"}}}); got["results"].([]any)[0] != true {
		t.Fatalf("the superuser was refused: %v", got)
	}
	if _, err := u.call(asAna, "sys:auth:can", map[string]any{"checks": []map[string]string{{"permission": "doc.read", "resourceId": "1"}}}); fault.CodeOf(err) != fault.CodeInvalid {
		t.Fatalf("a resource id without a type: %v", err)
	}
}

func TestTheDirectorySearchNeverLeaksAttributesOrDisabledUsers(t *testing.T) {
	u := docApp(t, app.Authz{})
	ctx := context.Background()
	acc := u.web().login.Accounts()
	for _, usr := range []identity.User{
		{Login: "anna", Name: "Anna Le", Email: "zed@corp.example", Attributes: map[string]any{"dept": "payroll-secret"}},
		{Login: "bob", Email: "an.bob@corp.example"},
		{Login: "andy", Email: "andy@corp.example"},
	} {
		made, err := acc.Create(ctx, usr, strongPassword, nil)
		if err != nil {
			t.Fatal(err)
		}
		if made.Login == "andy" {
			if _, err := acc.Update(ctx, made.ID, web.UserChange{Disabled: new(true)}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := u.web().stores.Teams.CreateTeam(ctx, identity.Team{ID: identity.NewID(), Name: "analysts", Source: identity.TeamManual}); err != nil {
		t.Fatal(err)
	}
	_, viewer := u.person(t, "vic", "viewer")
	if _, err := u.call(viewer, "sys:auth:directory:search", map[string]any{"query": "an"}); fault.CodeOf(err) != fault.CodeDenied {
		t.Fatalf("a caller without %s searched: %v", app.PermDirectoryRead, err)
	}
	_, finder := u.person(t, "fay", "finder")
	body, _ := json.Marshal(map[string]any{"query": "an"})
	raw, err := u.invoke(finder, "sys:auth:directory:search", body)
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"payroll-secret", "attributes", "zed@corp.example", "andy"} {
		if strings.Contains(string(raw), leak) {
			t.Fatalf("the search leaked %q: %s", leak, raw)
		}
	}
	var got struct {
		Entries []map[string]string `json:"entries"`
	}
	_ = json.Unmarshal(raw, &got)
	kinds := map[string]string{}
	for _, e := range got.Entries {
		kinds[e["displayName"]] = e["kind"]
		if e["displayName"] == "bob" && e["email"] != "an.bob@corp.example" {
			t.Fatalf("an email the query is a prefix of was not shown: %v", e)
		}
	}
	if len(got.Entries) != 3 || kinds["Anna Le"] != "user" || kinds["bob"] != "user" || kinds["analysts"] != "team" {
		t.Fatalf("entries = %v", got.Entries)
	}
	d := u.Directory()
	if one, err := d.Search(ctx, "an", 1); err != nil || len(one) != 1 {
		t.Fatalf("limit 1: %v %v", one, err)
	}
	if _, err := d.Search(ctx, "", 5); fault.CodeOf(err) != fault.CodeInvalid {
		t.Fatalf("an empty query listed the directory: %v", err)
	}
}

func TestDirectoryHoldersTellsDirectUsersFromTeamsAndSkipsDisabledUsers(t *testing.T) {
	u := docApp(t, app.Authz{})
	ctx := context.Background()
	acc := u.web().login.Accounts()
	made := map[string]identity.User{}
	for _, login := range []string{"ana", "bo", "cy", "dee"} {
		roles := []string{}
		if login == "ana" || login == "dee" {
			roles = []string{"editor"}
		}
		usr, err := acc.Create(ctx, identity.User{Login: login}, strongPassword, roles)
		if err != nil {
			t.Fatal(err)
		}
		made[login] = usr
	}
	dee := made["dee"]
	if _, err := acc.Update(ctx, dee.ID, web.UserChange{Disabled: new(true)}); err != nil {
		t.Fatal(err)
	}
	st := u.web().stores
	team := identity.Team{ID: identity.NewID(), Name: "writers", Source: identity.TeamManual}
	if err := st.Teams.CreateTeam(ctx, team); err != nil {
		t.Fatal(err)
	}
	for _, login := range []string{"bo", "dee"} {
		if err := st.Teams.AddMember(ctx, team.ID, made[login].ID, identity.TeamManual); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Bindings.Bind(ctx, identity.RoleBinding{SubjectKind: identity.SubjectTeam, SubjectID: team.ID, Role: "editor"}); err != nil {
		t.Fatal(err)
	}

	d := u.Directory()
	holders, err := d.Holders(ctx, "editor")
	if err != nil {
		t.Fatal(err)
	}
	want := []Ref{{Kind: identity.SubjectUser, ID: made["ana"].ID}, {Kind: identity.SubjectTeam, ID: team.ID}}
	if len(holders) != len(want) {
		t.Fatalf("holders = %+v, want ana directly and the team", holders)
	}
	for _, w := range want {
		if !slices.ContainsFunc(holders, func(r Ref) bool { return r.Kind == w.Kind && r.ID == w.ID }) {
			t.Fatalf("holders = %+v, missing %+v", holders, w)
		}
	}
	if _, err := d.Holders(ctx, ""); fault.CodeOf(err) != fault.CodeInvalid {
		t.Fatalf("an empty role listed holders: %v", err)
	}

	members, err := d.Members(ctx, team.ID)
	if err != nil || len(members) != 1 || members[0].Login != "bo" {
		t.Fatalf("members = %+v %v, want bo alone", members, err)
	}
	if _, err := d.Members(ctx, "no-such-team"); !errors.Is(err, identity.ErrNoTeam) {
		t.Fatalf("an unknown team: %v", err)
	}
}

func TestTheDirectoryIsNilWhenTheAppKeepsNoUsers(t *testing.T) {
	a, err := newApp(app.Options{URL: "scorix://app/index.html"})
	if err != nil {
		t.Fatal(err)
	}
	if a.Directory() != nil {
		t.Fatal("an app keeping no users handed out a directory")
	}
}

func TestASharerCanGrantOnlyOnTheirResourceAndOnlyShareableRoles(t *testing.T) {
	u := docApp(t, app.Authz{SharePermission: "doc.share", ShareableRoles: []string{"viewer", "editor"}})
	root := u.admin(t, "root")
	ana, asAna := u.person(t, "ana")
	bo, asBo := u.person(t, "bo")
	grant := func(who context.Context, cmd, subject, role, id string) error {
		_, err := u.call(who, "sys:auth:grants:"+cmd, map[string]any{"subjectKind": "user", "subjectId": subject, "role": role, "resourceType": "doc", "resourceId": id})
		return err
	}
	if err := grant(root, "grant", ana.ID, "owner", "1"); err != nil {
		t.Fatal(err)
	}
	if err := grant(asAna, "grant", bo.ID, "viewer", "1"); err != nil {
		t.Fatalf("the owner could not share a shareable role: %v", err)
	}
	for _, c := range []struct{ what, role, id string }{
		{"a resource the sharer does not own", "viewer", "2"},
		{"every resource of the type", "viewer", "*"},
		{"a role that is not shareable", "owner", "1"},
	} {
		if err := grant(asAna, "grant", bo.ID, c.role, c.id); fault.CodeOf(err) != fault.CodeDenied {
			t.Fatalf("%s: %v", c.what, err)
		}
	}
	listed, err := u.call(asAna, "sys:auth:grants:list", map[string]any{"resourceType": "doc", "resourceId": "1"})
	if err != nil || len(listed["grants"].([]any)) != 2 {
		t.Fatalf("the sharer's list of their resource: %v %v", listed, err)
	}
	for _, q := range []map[string]any{{}, {"resourceType": "doc", "resourceId": "2"}} {
		if _, err := u.call(asAna, "sys:auth:grants:list", q); fault.CodeOf(err) != fault.CodeDenied {
			t.Fatalf("the sharer listed %v: %v", q, err)
		}
	}
	if err := grant(asBo, "grant", bo.ID, "editor", "1"); fault.CodeOf(err) != fault.CodeDenied {
		t.Fatalf("a viewer shared: %v", err)
	}
	if err := grant(asAna, "revoke", ana.ID, "owner", "1"); fault.CodeOf(err) != fault.CodeDenied {
		t.Fatalf("a sharer revoked a role that is not shareable: %v", err)
	}
	if err := grant(asAna, "revoke", bo.ID, "viewer", "1"); err != nil {
		t.Fatalf("the owner could not unshare: %v", err)
	}
	if err := grant(root, "grant", bo.ID, "owner", "2"); err != nil {
		t.Fatalf("the admin lost the unscoped grant: %v", err)
	}
	if listed, err = u.call(root, "sys:auth:grants:list", map[string]any{}); err != nil || len(listed["grants"].([]any)) != 2 {
		t.Fatalf("the admin's full list: %v %v", listed, err)
	}
}

func TestASharerCannotGrantTheSuperuserRole(t *testing.T) {
	u := docApp(t, app.Authz{SharePermission: "doc.share", ShareableRoles: []string{"viewer"}})
	root := u.admin(t, "root")
	ana, asAna := u.person(t, "ana")
	if _, err := u.call(root, "sys:auth:grants:grant", map[string]any{"subjectKind": "user", "subjectId": ana.ID, "role": "owner", "resourceType": "doc", "resourceId": "1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := u.call(asAna, "sys:auth:grants:grant", map[string]any{"subjectKind": "user", "subjectId": ana.ID, "role": "admin", "resourceType": "doc", "resourceId": "1"}); fault.CodeOf(err) != fault.CodeDenied {
		t.Fatalf("the sharer granted the superuser role: %v", err)
	}
	engine, _ := local.NewMemory(docRoles)
	a, err := newApp(app.Options{URL: "scorix://app/index.html", Authz: app.Authz{Engine: engine, Roles: docRoles, Superuser: "admin", SharePermission: "doc.share", ShareableRoles: []string{"viewer", "admin"}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.startAuthz(false); err == nil || !strings.Contains(err.Error(), "superuser") {
		t.Fatalf("a shareable superuser role started: %v", err)
	}
}

func TestRevokingWhatNobodyHoldsOrSharingEndsNobodysSessions(t *testing.T) {
	u := docApp(t, app.Authz{SharePermission: "doc.share", ShareableRoles: []string{"viewer"}})
	root := u.admin(t, "root")
	ana, asAna := u.person(t, "ana")
	bo, _ := u.person(t, "bo")
	grant := func(who context.Context, cmd, role string) {
		t.Helper()
		subject := bo.ID
		if role == "owner" {
			subject = ana.ID
		}
		if _, err := u.call(who, "sys:auth:grants:"+cmd, map[string]any{"subjectKind": "user", "subjectId": subject, "role": role, "resourceType": "doc", "resourceId": "1"}); err != nil {
			t.Fatal(err)
		}
	}
	stamp := func() string {
		t.Helper()
		got, err := u.web().dir.Get(context.Background(), bo.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got.Stamp
	}
	grant(root, "grant", "owner")
	before := stamp()
	grant(asAna, "revoke", "viewer")
	grant(root, "revoke", "viewer")
	if _, err := u.call(root, "sys:auth:bindings:revoke", map[string]any{"subjectKind": "user", "subjectId": bo.ID, "role": "viewer"}); err != nil {
		t.Fatal(err)
	}
	if stamp() != before {
		t.Fatal("revoking a grant nobody holds ended bo's sessions")
	}
	grant(asAna, "grant", "viewer")
	grant(asAna, "revoke", "viewer")
	if stamp() != before {
		t.Fatal("a sharer ended bo's sessions by sharing and unsharing")
	}
	grant(root, "grant", "viewer")
	grant(root, "revoke", "viewer")
	if stamp() == before {
		t.Fatal("an administrator's revoke left bo's sessions running")
	}
}
