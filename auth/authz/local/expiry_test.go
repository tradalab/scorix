package local_test

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/tradalab/scorix/auth/authz/local"
	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/kernel"
)

func grantAll(t *testing.T, e *local.Engine, ts ...authz.Tuple) {
	t.Helper()
	for _, tu := range ts {
		if err := e.Grant(context.Background(), tu); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAnExpiredGrantNoLongerAllows(t *testing.T) {
	past, later := time.Now().Add(-time.Second), time.Now().Add(time.Hour)
	for _, b := range backends() {
		t.Run(b.name, func(t *testing.T) {
			e, _ := b.open(t, roles)
			ctx := context.Background()
			grantAll(t, e,
				authz.Tuple{Subject: user("ana"), Relation: "editor", Resource: doc("d1"), Expires: past},
				authz.Tuple{Subject: user("bo"), Relation: "editor", Resource: doc("d1"), Expires: later},
				authz.Tuple{Subject: user("cy"), Relation: "viewer", Expires: past},
				authz.Tuple{Subject: user("cy"), Relation: "editor", Resource: doc(local.Any), Expires: past},
			)
			for _, c := range []struct {
				who, action string
				on          authz.Entity
				allow       bool
			}{
				{"ana", "doc.write", doc("d1"), false},
				{"bo", "doc.write", doc("d1"), true},
				{"cy", "doc.read", authz.Entity{}, false},
				{"cy", "doc.read", doc("d1"), false},
			} {
				d, err := e.Check(ctx, authz.Request{Subject: user(c.who), Action: c.action, Resource: c.on})
				if err != nil || d.Allow != c.allow {
					t.Errorf("%s %s on %v = %+v %v, want allow %v", c.who, c.action, c.on, d, err, c.allow)
				}
			}
			grantAll(t, e, authz.Tuple{Subject: user("ana"), Relation: "editor", Resource: doc("d1")})
			if d, err := e.Check(ctx, authz.Request{Subject: user("ana"), Action: "doc.write", Resource: doc("d1")}); err != nil || !d.Allow {
				t.Fatalf("granting again without an expiry = %+v %v, want allowed", d, err)
			}
		})
	}
}

func TestAnExpiredGrantDropsOutOfListsAndPlans(t *testing.T) {
	past, later := time.Now().Add(-time.Second), time.Now().Add(time.Hour).Truncate(time.Microsecond)
	for _, b := range backends() {
		t.Run(b.name, func(t *testing.T) {
			e, _ := b.open(t, roles)
			ctx := context.Background()
			grantAll(t, e,
				authz.Tuple{Subject: user("ana"), Relation: "viewer", Resource: doc("d1"), Expires: past},
				authz.Tuple{Subject: user("ana"), Relation: "viewer", Resource: doc("d2"), Expires: later},
				authz.Tuple{Subject: user("ana"), Relation: "viewer", Resource: folder("f1"), Expires: past},
				authz.Tuple{Subject: user("bo"), Relation: "viewer", Resource: doc(local.Any), Expires: past},
			)
			if err := e.SetParent(ctx, doc("d3"), folder("f1")); err != nil {
				t.Fatal(err)
			}
			ids, _, err := e.List(ctx, user("ana"), "doc.read", "doc", authz.Page{})
			if err != nil || !reflect.DeepEqual(ids, []string{"d2"}) {
				t.Errorf("List = %v %v, want only d2", ids, err)
			}
			f, err := e.Plan(ctx, user("ana"), "doc.read", "doc")
			if err != nil || f.Kind != kernel.FilterIDs || !reflect.DeepEqual(f.IDs, []string{"d2"}) {
				t.Errorf("Plan = %+v %v, want ids [d2]", f, err)
			}
			if f, err := e.Plan(ctx, user("bo"), "doc.read", "doc"); err != nil || f.Kind != kernel.FilterNever {
				t.Errorf("Plan of an expired * grant = %+v %v, want never", f, err)
			}
			ts, _, err := e.Tuples(ctx, authz.TupleQuery{Subject: user("ana")})
			if err != nil || len(ts) != 1 || ts[0].Resource.ID != "d2" || !ts[0].Expires.Equal(later) {
				t.Errorf("Tuples = %+v %v, want d2 until %v", ts, err, later)
			}
			n, err := e.SweepExpired(ctx, time.Now())
			if err != nil || n != 3 {
				t.Errorf("SweepExpired = %d %v, want the three expired grants", n, err)
			}
		})
	}
}

func TestExplainSaysWhichGrantAllowed(t *testing.T) {
	for _, b := range backends() {
		t.Run(b.name, func(t *testing.T) {
			w := build(t, b)
			ctx := context.Background()
			sub := func(id string) authz.Entity {
				e, err := w.a.Subject(ctx, kernel.Principal{Kind: kernel.User, ID: id})
				if err != nil {
					t.Fatal(err)
				}
				return e
			}
			cases := []struct {
				rule, who, action string
				on                authz.Entity
				want              map[string]any
			}{
				{"a role bound everywhere", "global", "doc.read", doc("d9"), map[string]any{"role": "viewer", "scope": "global"}},
				{"a role bound to a team", "teamer", "doc.write", doc("d9"), map[string]any{"role": "editor", "scope": "global", "team": "T", "team_name": "editors"}},
				{"a grant on the resource", "direct", "doc.write", doc("d1"), map[string]any{"role": "editor", "scope": "resource", "resource": "doc:d1"}},
				{"a grant on an ancestor", "parented", "doc.read", doc("d2"), map[string]any{"role": "viewer", "scope": "ancestor", "resource": "folder:f1"}},
				{"a grant on every resource of the type", "star", "doc.read", doc("d7"), map[string]any{"role": "viewer", "scope": "any", "resource": "doc:*"}},
				{"a grant to a team on the resource", "teamgrant", "doc.write", doc("d1"), map[string]any{"role": "editor", "scope": "resource", "resource": "doc:d1", "team": "R", "team_name": "d1-editors"}},
				{"the superuser", "root", "doc.write", doc("d1"), map[string]any{"superuser": "root"}},
			}
			for _, c := range cases {
				d := w.a.Explain(ctx, authz.Request{Subject: sub(c.who), Action: c.action, Resource: c.on})
				if !d.Allow || !reflect.DeepEqual(d.Context, c.want) {
					t.Errorf("%s: Explain = %+v, want allowed with %v", c.rule, d, c.want)
				}
			}
			d := w.a.Explain(ctx, authz.Request{Subject: sub("nobody"), Action: "doc.read", Resource: doc("d1")})
			if d.Allow || d.Reason == "" {
				t.Errorf("a refusal = %+v, want a reason", d)
			}
		})
	}
}

func TestCheckWithoutARoleIgnoresItEverywhereAndOnAResource(t *testing.T) {
	for _, b := range backends() {
		t.Run(b.name, func(t *testing.T) {
			e := build(t, b).e
			for _, c := range []struct {
				who, action, without string
				want                 bool
			}{
				{"global", "doc.read", "viewer", false},
				{"global", "doc.read", "editor", true},
				{"direct", "doc.write", "editor", false},
				{"direct", "doc.write", "viewer", true},
			} {
				d, err := e.CheckWithout(context.Background(), authz.Request{Subject: user(c.who), Action: c.action, Resource: doc("d1")}, c.without)
				if err != nil || d.Allow != c.want {
					t.Errorf("%s %s without %s = %+v %v, want allow %v", c.who, c.action, c.without, d, err, c.want)
				}
			}
		})
	}
}
