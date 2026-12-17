package local_test

import (
	"context"
	"testing"

	"github.com/tradalab/scorix/auth/authz/local"
	"github.com/tradalab/scorix/authz"
)

func TestAGrantOnAResourceWithoutATypeNeverBecomesARoleEverywhere(t *testing.T) {
	e, s := local.NewMemory(roles)
	ctx := context.Background()
	tu := authz.Tuple{Subject: user("ana"), Relation: "editor", Resource: authz.Entity{ID: "d1"}}
	if err := e.Grant(ctx, tu); err == nil {
		t.Error("Grant took a resource id with no type")
	}
	got, err := s.Bindings.RolesOf(ctx, "ana")
	if err != nil || len(got) != 0 {
		t.Fatalf("ana holds %v everywhere (%v)", got, err)
	}
	if err := e.Revoke(ctx, tu); err == nil {
		t.Error("Revoke took a resource id with no type")
	}
}
