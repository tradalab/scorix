package app

import (
	"context"
	"testing"

	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/kernel"
)

func TestOnlyTheLocalUserAtThisDeviceSkipsAuthz(t *testing.T) {
	a, err := New(Options{URL: "scorix://app/index.html", Authz: Authz{Engine: denyEngine{}}})
	if err != nil {
		t.Fatal(err)
	}
	a.Rule("keys:flush", kernel.Rule{Permission: "keys.admin"})
	a.authorizer.Store(authz.New(denyEngine{}, authz.Options{}))
	pol := a.policy()
	planner := pol.(kernel.ResourcePlanner)
	doc := kernel.Resource{Type: "doc", ID: "1"}
	local := LocalPrincipal()
	for _, via := range []kernel.Via{kernel.ViaIPC, kernel.ViaCLI} {
		ctx := caller(context.Background(), via, local)
		if err := pol.Allow(ctx, local, "keys.admin"); err != nil {
			t.Errorf("%s: %v", via, err)
		}
		if held, known := a.globalPermissions(ctx, local); !known || len(held) != len(a.declaredPermissions()) {
			t.Errorf("%s holds %v", via, held)
		}
	}
	for _, via := range []kernel.Via{kernel.ViaWebSocket, kernel.ViaConnect, kernel.ViaREST, kernel.ViaMCP} {
		ctx := caller(context.Background(), via, local)
		if err := pol.Allow(ctx, local, "keys.admin"); err == nil {
			t.Errorf("%s caller named %s passed Allow", via, local.ID)
		}
		if err := pol.(kernel.ResourcePolicy).AllowOn(ctx, local, "doc.read", doc); err == nil {
			t.Errorf("%s caller passed AllowOn", via)
		}
		if ok, _ := pol.(kernel.ResourceBatchPolicy).AllowMany(ctx, local, "doc.read", []kernel.Resource{doc}); ok[0] {
			t.Errorf("%s caller passed AllowMany", via)
		}
		if f, _ := planner.PlanFor(ctx, local, "doc.read", "doc"); f.Kind == kernel.FilterAlways {
			t.Errorf("%s caller planned to see everything", via)
		}
		if held, _ := a.globalPermissions(ctx, local); len(held) != 0 {
			t.Errorf("%s caller holds %v", via, held)
		}
	}
}
