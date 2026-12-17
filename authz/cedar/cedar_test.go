package cedar

import (
	"context"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	cedargo "github.com/cedar-policy/cedar-go"

	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/authz/authztest"
)

func mustUID(t *testing.T, e authz.Entity) cedargo.EntityUID {
	t.Helper()
	u, err := principalUID(e)
	if e.Type != "user" && e.Type != "team" {
		u, err = uid(e.Type, e.ID)
	}
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func entitiesOf(t *testing.T, m authztest.Model) cedargo.EntityMap {
	t.Helper()
	holders := map[cedargo.EntityUID]map[string][]cedargo.Value{}
	parents := map[cedargo.EntityUID]cedargo.EntityUID{}
	add := func(u cedargo.EntityUID) {
		if holders[u] == nil {
			holders[u] = map[string][]cedargo.Value{}
		}
	}
	for _, tu := range m.Tuples {
		res := mustUID(t, tu.Resource)
		add(res)
		holders[res][tu.Relation] = append(holders[res][tu.Relation], mustUID(t, tu.Subject))
	}
	for _, p := range m.Parents {
		child, parent := mustUID(t, p.Child), mustUID(t, p.Parent)
		add(child)
		add(parent)
		parents[child] = parent
	}
	out := cedargo.EntityMap{}
	for u, roles := range holders {
		attrs := cedargo.RecordMap{}
		for role, subjects := range roles {
			attrs[cedargo.String(role)] = cedargo.NewSet(subjects...)
		}
		ent := cedargo.Entity{UID: u}
		if p, ok := parents[u]; ok {
			attrs["parent"] = p
			ent.Parents = cedargo.NewEntityUIDSet(p)
		}
		ent.Attributes = cedargo.NewRecord(attrs)
		out[u] = ent
	}
	return out
}

func shared(t *testing.T, m authztest.Model) *Engine {
	t.Helper()
	policies, err := os.ReadFile("testdata/policies.cedar")
	if err != nil {
		t.Fatal(err)
	}
	entities := entitiesOf(t, m)
	e, err := New(Options{Policies: policies, Entities: func(context.Context, authz.Request) (cedargo.EntityMap, error) {
		return entities, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestTheSharedModelHoldsThroughEveryCapability(t *testing.T) {
	authztest.Run(t, func(t *testing.T, m authztest.Model) authz.Engine { return shared(t, m) })
}

func user(id string) authz.Entity { return authz.Entity{Type: "user", ID: id} }

var connA = authz.Entity{Type: "connection", ID: "a"}

func TestARoleInTheSubjectPropertiesBecomesAParent(t *testing.T) {
	e := shared(t, authztest.Shared)
	cy := user("cy")
	cy.Properties = map[string]any{"roles": []string{"superuser"}}
	d, err := e.Check(context.Background(), authz.Request{Subject: cy, Action: "connection.write", Resource: connA})
	if err != nil || !d.Allow || d.Reason != "superuser" {
		t.Fatalf("cy as superuser: %+v %v", d, err)
	}
}

func TestATeamInTheSubjectPropertiesReachesATeamGrant(t *testing.T) {
	m := authztest.Shared
	m.Tuples = append(m.Tuples[:len(m.Tuples):len(m.Tuples)], authz.Tuple{Subject: authz.Entity{Type: "team", ID: "ops"}, Relation: "admin", Resource: connA})
	e := shared(t, m)
	cy := user("cy")
	req := authz.Request{Subject: cy, Action: "connection.write", Resource: connA}
	if d, err := e.Check(context.Background(), req); err != nil || d.Allow {
		t.Fatalf("cy outside team ops: %+v %v", d, err)
	}
	req.Subject.Properties = map[string]any{"teams": []any{"ops"}}
	if d, err := e.Check(context.Background(), req); err != nil || !d.Allow {
		t.Fatalf("cy in team ops: %+v %v", d, err)
	}
}

func TestAPolicyThatFailsToEvaluateDenies(t *testing.T) {
	e, err := New(Options{Policies: []byte(`
permit (principal, action, resource);
forbid (principal, action, resource) when { context.ip.isIpv4() };
`)})
	if err != nil {
		t.Fatal(err)
	}
	d, err := e.Check(context.Background(), authz.Request{Subject: user("ana"), Action: "connection.read", Resource: connA, Context: map[string]any{"ip": "not an ip"}})
	if err != nil || d.Allow || !strings.HasPrefix(d.Reason, "cedar_error") {
		t.Fatalf("erroring forbid: %+v %v", d, err)
	}
}

func TestContextValuesReachThePolicies(t *testing.T) {
	e, err := New(Options{Policies: []byte(`
permit (principal, action, resource)
when { context.via == "web" && context.amr.contains("otp") && context.level > 2 && context.auth_time > datetime("2026-01-01") };
`)})
	if err != nil {
		t.Fatal(err)
	}
	ctx := map[string]any{"via": "web", "amr": []string{"pwd", "otp"}, "level": 3, "auth_time": time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	d, err := e.Check(context.Background(), authz.Request{Subject: user("ana"), Action: "x", Resource: connA, Context: ctx})
	if err != nil || !d.Allow {
		t.Fatalf("context: %+v %v", d, err)
	}
}

func TestAContextValueWithoutACedarFormIsAnError(t *testing.T) {
	e := shared(t, authztest.Shared)
	_, err := e.Check(context.Background(), authz.Request{Subject: user("ana"), Action: "connection.read", Resource: connA, Context: map[string]any{"ch": make(chan int)}})
	if err == nil {
		t.Fatal("a channel in the context was accepted")
	}
}

func TestNewWantsExactlyOnePolicySource(t *testing.T) {
	if _, err := New(Options{}); err == nil {
		t.Error("New without policies did not fail")
	}
	if _, err := New(Options{Policies: []byte("permit (principal, action, resource);"), PolicySet: cedargo.NewPolicySet()}); err == nil {
		t.Error("New with both policy sources did not fail")
	}
	if _, err := New(Options{Policies: []byte("permit (")}); err == nil {
		t.Error("New with broken policies did not fail")
	}
}

func TestADecisionNamesTheCedarPoliciesThatDecidedIt(t *testing.T) {
	e, err := New(Options{Policies: []byte(`
@id("readers") permit (principal, action == Action::"connection.read", resource);
@id("no-writes") forbid (principal, action == Action::"connection.write", resource);
`)})
	if err != nil {
		t.Fatal(err)
	}
	d, err := e.Check(context.Background(), authz.Request{Subject: user("ana"), Action: "connection.read", Resource: connA})
	if err != nil || !d.Allow || !reflect.DeepEqual(d.Context["reasons"], []string{"policy0"}) {
		t.Fatalf("read: %+v %v, want reasons [policy0]", d, err)
	}
	d, err = e.Check(context.Background(), authz.Request{Subject: user("ana"), Action: "connection.write", Resource: connA})
	if err != nil || d.Allow || !reflect.DeepEqual(d.Context["reasons"], []string{"policy1"}) {
		t.Fatalf("write: %+v %v, want the forbid as reason", d, err)
	}
}

func TestAPermissionWithoutAResourceIsAskedOnGlobal(t *testing.T) {
	e, err := New(Options{Policies: []byte(`permit(principal == User::"ana", action == Action::"app.settings", resource == global::"global");`)})
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]bool{"ana": true, "bo": false} {
		d, err := e.Check(context.Background(), authz.Request{Subject: authz.Entity{Type: "user", ID: id}, Action: "app.settings"})
		if err != nil || d.Allow != want {
			t.Errorf("%s = %+v %v, want allow %v", id, d, err, want)
		}
	}
}
