package auth

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/tradalab/scorix/app"
	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/internal/ipc"
	"github.com/tradalab/scorix/kernel"
)

func TestJoiningATeamNeedsEveryGrantTheTeamHolds(t *testing.T) {
	roles := append([]authz.Role{{Name: "lead", Permissions: []string{app.PermRolesGrant}}}, docRoles...)
	u := bootWith(t, filepath.Join(t.TempDir(), "app.db"), app.Options{Authz: app.Authz{Roles: roles, Superuser: "admin"}}, func(a *appAuth) {
		for _, perm := range []string{"doc.read", "doc.write", "doc.share"} {
			name := "app:" + perm
			a.Command(name, func(context.Context, json.RawMessage, ipc.Stream) (any, error) { return nil, nil })
			a.Rule(name, kernel.Rule{Permission: perm, Effect: kernel.EffectMutating, Resource: kernel.ResourceRef{Type: "doc", Field: "id"}})
		}
	})
	root := u.admin(t, "root")
	lead, asLead := u.person(t, "lead", "lead")
	bo, _ := u.person(t, "bo")
	must := func(name string, req map[string]any) map[string]any {
		t.Helper()
		out, err := u.call(root, name, req)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return out
	}
	team := must("sys:auth:teams:create", map[string]any{"name": "writers"})
	must("sys:auth:grants:grant", map[string]any{"subjectKind": "team", "subjectId": team["id"], "role": "editor", "resourceType": "doc", "resourceId": "1"})
	must("sys:auth:grants:grant", map[string]any{"subjectKind": "team", "subjectId": team["id"], "role": "owner", "resourceType": "doc", "resourceId": "2"})
	join := map[string]any{"teamId": team["id"], "userId": bo.ID}
	if _, err := u.call(asLead, "sys:auth:teams:addMember", join); fault.CodeOf(err) != fault.CodeDenied {
		t.Fatalf("a lead holding none of the team's grants added a member: %v", err)
	}
	must("sys:auth:grants:grant", map[string]any{"subjectKind": "user", "subjectId": lead.ID, "role": "editor", "resourceType": "doc", "resourceId": "1"})
	if _, err := u.call(asLead, "sys:auth:teams:addMember", join); fault.CodeOf(err) != fault.CodeDenied {
		t.Fatalf("a lead holding one of the team's two grants added a member: %v", err)
	}
	must("sys:auth:grants:grant", map[string]any{"subjectKind": "user", "subjectId": lead.ID, "role": "owner", "resourceType": "doc", "resourceId": "2"})
	if _, err := u.call(asLead, "sys:auth:teams:addMember", join); err != nil {
		t.Fatalf("a lead holding every grant of the team: %v", err)
	}
	must("sys:auth:grants:revoke", map[string]any{"subjectKind": "user", "subjectId": lead.ID, "role": "owner", "resourceType": "doc", "resourceId": "2"})
	b := u.browser(t)
	u.signIn(t, b, "lead", strongPassword)
	asLead = asSession(u.session(t, b))
	if _, err := u.call(asLead, "sys:auth:teams:removeMember", join); fault.CodeOf(err) != fault.CodeDenied {
		t.Fatalf("a lead no longer holding the owner grant removed a member: %v", err)
	}
}

func TestDeletingATeamNeedsEveryRoleAndGrantTheTeamHolds(t *testing.T) {
	roles := append([]authz.Role{{Name: "lead", Permissions: []string{app.PermRolesGrant}}}, docRoles...)
	u := bootWith(t, filepath.Join(t.TempDir(), "app.db"), app.Options{Authz: app.Authz{Roles: roles, Superuser: "admin"}}, func(a *appAuth) {
		for _, perm := range []string{"doc.read", "doc.write", "doc.share"} {
			name := "app:" + perm
			a.Command(name, func(context.Context, json.RawMessage, ipc.Stream) (any, error) { return nil, nil })
			a.Rule(name, kernel.Rule{Permission: perm, Effect: kernel.EffectMutating, Resource: kernel.ResourceRef{Type: "doc", Field: "id"}})
		}
	})
	root := u.admin(t, "root")
	_, asLead := u.person(t, "lead", "lead")
	must := func(name string, req map[string]any) map[string]any {
		t.Helper()
		out, err := u.call(root, name, req)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return out
	}
	admins := must("sys:auth:teams:create", map[string]any{"name": "admins"})
	must("sys:auth:bindings:grant", map[string]any{"subjectKind": "team", "subjectId": admins["id"], "role": "admin"})
	if _, err := u.call(asLead, "sys:auth:teams:delete", map[string]any{"id": admins["id"]}); fault.CodeOf(err) != fault.CodeDenied {
		t.Fatalf("a lead deleted a team bound to the superuser role: %v", err)
	}
	owners := must("sys:auth:teams:create", map[string]any{"name": "owners"})
	must("sys:auth:grants:grant", map[string]any{"subjectKind": "team", "subjectId": owners["id"], "role": "owner", "resourceType": "doc", "resourceId": "2"})
	if _, err := u.call(asLead, "sys:auth:teams:delete", map[string]any{"id": owners["id"]}); fault.CodeOf(err) != fault.CodeDenied {
		t.Fatalf("a lead deleted a team holding a grant the lead does not hold: %v", err)
	}
	plain := must("sys:auth:teams:create", map[string]any{"name": "plain"})
	if _, err := u.call(asLead, "sys:auth:teams:delete", map[string]any{"id": plain["id"]}); err != nil {
		t.Fatalf("a lead deleting a team with no roles or grants: %v", err)
	}
}
