package authz

import (
	"context"
	"testing"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
)

func TestDeclaredRolesFromSignInClaimsDecideWithNoStore(t *testing.T) {
	roles := []Role{
		{Name: "admin", Permissions: []string{"users.manage"}},
		{Name: "editor", Permissions: []string{"doc.edit"}},
	}
	held := map[string][]string{"ana": {"editor"}, "root": {"admin"}}
	src := func(_ context.Context, subject string) []string { return held[subject] }
	az := New(NewClaimEngine(roles, src), Options{Superuser: "admin", Roles: roles})
	ctx := context.Background()
	ana := kernel.Principal{Kind: kernel.User, ID: "ana"}
	if err := az.Allow(ctx, ana, "doc.edit"); err != nil {
		t.Fatalf("an editor by claim: %v", err)
	}
	if err := az.Allow(ctx, ana, "users.manage"); fault.CodeOf(err) != fault.CodeDenied {
		t.Fatalf("an editor managed users: %v", err)
	}
	if got, known := az.Permissions(ctx, ana, []string{"doc.edit", "users.manage"}); !known || len(got) != 1 || got[0] != "doc.edit" {
		t.Fatalf("Permissions = %v %v", got, known)
	}
	root := kernel.Principal{Kind: kernel.User, ID: "root"}
	if err := az.Allow(ctx, root, "anything.at.all"); err != nil {
		t.Fatalf("the superuser role from a claim did not pass every check: %v", err)
	}
	if ok, err := az.Superuser(ctx, root); !ok || err != nil {
		t.Fatalf("Superuser: %v %v", ok, err)
	}
}
