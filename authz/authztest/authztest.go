// Package authztest is the conformance suite every authz.Engine adapter runs against one
// shared model: ana is admin on connection:a, bo is reader on group:g which holds
// connection:b, and cy holds nothing.
package authztest

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/kernel"
)

// Parent says Child sits in Parent, such as a connection in a group.
type Parent struct {
	Child, Parent authz.Entity
}

// Model is what an adapter loads before the suite runs, in its own policy language or
// through its Writer.
type Model struct {
	Roles   []authz.Role
	Tuples  []authz.Tuple
	Parents []Parent
}

func user(id string) authz.Entity { return authz.Entity{Type: "user", ID: id} }

func conn(id string) authz.Entity { return authz.Entity{Type: "connection", ID: id} }

// Shared is the model every adapter is held to.
var Shared = Model{
	Roles: []authz.Role{
		{Name: "admin", Permissions: []string{"connection.read", "connection.write"}},
		{Name: "reader", Permissions: []string{"connection.read", "group.read"}},
	},
	Tuples: []authz.Tuple{
		{Subject: user("ana"), Relation: "admin", Resource: conn("a")},
		{Subject: user("bo"), Relation: "reader", Resource: authz.Entity{Type: "group", ID: "g"}},
	},
	Parents: []Parent{{Child: conn("b"), Parent: authz.Entity{Type: "group", ID: "g"}}},
}

// Setup is a fresh engine that holds m; the suite calls it once per test.
type Setup func(t *testing.T, m Model) authz.Engine

// Case is one request of the suite and whether the model allows it.
type Case struct {
	Subject, Action string
	Resource        authz.Entity
	Allow           bool
}

// Cases are the requests the suite checks.
var Cases = []Case{
	{"ana", "connection.read", conn("a"), true},
	{"ana", "connection.write", conn("a"), true},
	{"ana", "connection.read", conn("b"), false},
	{"ana", "connection.write", conn("b"), false},
	{"ana", "connection.read", conn("c"), false},
	{"ana", "connection.delete", conn("a"), false},
	{"bo", "connection.read", conn("b"), true},
	{"bo", "group.read", authz.Entity{Type: "group", ID: "g"}, true},
	{"bo", "connection.write", conn("b"), false},
	{"bo", "connection.read", conn("a"), false},
	{"bo", "connection.read", conn("c"), false},
	{"cy", "connection.read", conn("a"), false},
	{"cy", "connection.read", conn("b"), false},
	{"cy", "group.read", authz.Entity{Type: "group", ID: "g"}, false},
}

func (c Case) request() authz.Request {
	return authz.Request{Subject: user(c.Subject), Action: c.Action, Resource: c.Resource}
}

func (c Case) String() string {
	return fmt.Sprintf("%s %s %s:%s", c.Subject, c.Action, c.Resource.Type, c.Resource.ID)
}

// Run holds the engine setup makes to the shared model, through every capability it has.
func Run(t *testing.T, setup Setup) {
	t.Run("TestEachCaseIsDecidedAsTheModelSays", func(t *testing.T) { testCheck(t, setup(t, Shared)) })
	t.Run("TestCheckManyAnswersEachRequestInOrder", func(t *testing.T) { testBatch(t, setup(t, Shared)) })
	t.Run("TestListNamesExactlyWhatMayBeSeen", func(t *testing.T) { testList(t, setup(t, Shared)) })
	t.Run("TestAPlanAdmitsExactlyWhatMayBeSeen", func(t *testing.T) { testPlan(t, setup(t, Shared)) })
	t.Run("TestAGrantAllowsAndItsRevokeDenies", func(t *testing.T) { testWriter(t, setup(t, Shared)) })
}

func testCheck(t *testing.T, e authz.Engine) {
	for _, c := range Cases {
		d, err := e.Check(context.Background(), c.request())
		if err != nil || d.Allow != c.Allow {
			t.Errorf("%s: allow %v %v, want %v", c, d.Allow, err, c.Allow)
		}
	}
}

func testBatch(t *testing.T, e authz.Engine) {
	b, ok := e.(authz.Batcher)
	if !ok {
		t.Skip("the engine is not a Batcher")
	}
	reqs := make([]authz.Request, len(Cases))
	for i, c := range Cases {
		reqs[i] = c.request()
	}
	ds, err := b.CheckMany(context.Background(), reqs)
	if err != nil || len(ds) != len(Cases) {
		t.Fatalf("CheckMany = %d decisions, %v", len(ds), err)
	}
	for i, c := range Cases {
		if ds[i].Allow != c.Allow {
			t.Errorf("%s: allow %v, want %v", c, ds[i].Allow, c.Allow)
		}
	}
}

var visible = map[string][]string{"ana": {"a"}, "bo": {"b"}, "cy": nil}

func testList(t *testing.T, e authz.Engine) {
	l, ok := e.(authz.Lister)
	if !ok {
		t.Skip("the engine is not a Lister")
	}
	for who, want := range visible {
		var got []string
		page := authz.Page{Limit: 1}
		for range 10 {
			ids, next, err := l.List(context.Background(), user(who), "connection.read", "connection", page)
			if err != nil {
				t.Fatalf("%s: %v", who, err)
			}
			got = append(got, ids...)
			if next.Token == "" {
				break
			}
			page = authz.Page{Token: next.Token, Limit: 1}
		}
		slices.Sort(got)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s may see %v, want %v", who, got, want)
		}
	}
}

func testPlan(t *testing.T, e authz.Engine) {
	p, ok := e.(authz.Planner)
	if !ok {
		t.Skip("the engine is not a Planner")
	}
	for who, want := range visible {
		f, err := p.Plan(context.Background(), user(who), "connection.read", "connection")
		if err != nil {
			t.Fatalf("%s: %v", who, err)
		}
		var got []string
		for _, id := range []string{"a", "b", "c"} {
			admitted, err := admits(e, f, user(who), id)
			if err != nil {
				t.Fatalf("%s: %v", who, err)
			}
			if admitted {
				got = append(got, id)
			}
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: plan %+v admits %v, want %v", who, f, got, want)
		}
	}
}

func admits(e authz.Engine, f kernel.Filter, subject authz.Entity, id string) (bool, error) {
	switch f.Kind {
	case kernel.FilterAlways:
		return true, nil
	case kernel.FilterNever:
		return false, nil
	case kernel.FilterIDs:
		return slices.Contains(f.IDs, id), nil
	case kernel.FilterCheck:
		d, err := e.Check(context.Background(), authz.Request{Subject: subject, Action: "connection.read", Resource: conn(id)})
		return d.Allow, err
	case kernel.FilterCond:
		if f.Cond == nil {
			return false, fmt.Errorf("a cond filter without a condition")
		}
		return matches(*f.Cond, id)
	}
	return false, fmt.Errorf("filter kind %q is not known", f.Kind)
}

func matches(c kernel.Cond, id string) (bool, error) {
	switch c.Op {
	case kernel.CondEq, kernel.CondNe, kernel.CondIn:
		if c.Attr != "id" && !strings.HasSuffix(c.Attr, ".id") {
			return false, fmt.Errorf("attribute %q cannot be judged, the suite knows only id", c.Attr)
		}
		switch c.Op {
		case kernel.CondEq:
			return c.Value == id, nil
		case kernel.CondNe:
			return c.Value != id, nil
		}
		return slices.Contains(c.Values, any(id)), nil
	case kernel.CondAnd, kernel.CondOr:
		for _, a := range c.Args {
			ok, err := matches(a, id)
			if err != nil {
				return false, err
			}
			if ok == (c.Op == kernel.CondOr) {
				return ok, nil
			}
		}
		return c.Op == kernel.CondAnd, nil
	case kernel.CondNot:
		if len(c.Args) != 1 {
			return false, fmt.Errorf("not takes one condition, got %d", len(c.Args))
		}
		ok, err := matches(c.Args[0], id)
		return !ok, err
	}
	return false, fmt.Errorf("condition op %q is not known", c.Op)
}

// Allows says whether m lets r through: a role holding r.Action bound to r.Subject on the
// resource or on one of its ancestors. Fake engines in adapter tests decide with it.
func (m Model) Allows(r authz.Request) bool {
	held := map[string]bool{}
	for _, role := range m.Roles {
		if slices.Contains(role.Permissions, r.Action) {
			held[role.Name] = true
		}
	}
	on := r.Resource
	for range 5 {
		for _, t := range m.Tuples {
			if t.Subject.Type == r.Subject.Type && t.Subject.ID == r.Subject.ID && held[t.Relation] &&
				t.Resource.Type == on.Type && t.Resource.ID == on.ID {
				return true
			}
		}
		parent, ok := m.parentOf(on)
		if !ok {
			return false
		}
		on = parent
	}
	return false
}

func (m Model) parentOf(e authz.Entity) (authz.Entity, bool) {
	for _, p := range m.Parents {
		if p.Child.Type == e.Type && p.Child.ID == e.ID {
			return p.Parent, true
		}
	}
	return authz.Entity{}, false
}

// Visible is the sorted ids of the resources of typ that m names and lets subject take action on.
func (m Model) Visible(subject authz.Entity, action, typ string) []string {
	var named []authz.Entity
	for _, t := range m.Tuples {
		named = append(named, t.Resource)
	}
	for _, p := range m.Parents {
		named = append(named, p.Child, p.Parent)
	}
	var ids []string
	for _, e := range named {
		if e.Type == typ && !slices.Contains(ids, e.ID) && m.Allows(authz.Request{Subject: subject, Action: action, Resource: e}) {
			ids = append(ids, e.ID)
		}
	}
	slices.Sort(ids)
	return ids
}

func testWriter(t *testing.T, e authz.Engine) {
	w, ok := e.(authz.Writer)
	if !ok {
		t.Skip("the engine is not a Writer")
	}
	ctx := context.Background()
	grant := authz.Tuple{Subject: user("cy"), Relation: "reader", Resource: conn("c")}
	read := authz.Request{Subject: user("cy"), Action: "connection.read", Resource: conn("c")}
	if err := w.Grant(ctx, grant); err != nil {
		t.Fatal(err)
	}
	if d, err := e.Check(ctx, read); err != nil || !d.Allow {
		t.Fatalf("after Grant: allow %v %v", d.Allow, err)
	}
	tuples, _, err := w.Tuples(ctx, authz.TupleQuery{Subject: user("cy")})
	if err != nil || !reflect.DeepEqual(tuples, []authz.Tuple{grant}) {
		t.Fatalf("Tuples(cy) = %+v %v, want %+v", tuples, err, grant)
	}
	if err := w.Revoke(ctx, grant); err != nil {
		t.Fatal(err)
	}
	if d, err := e.Check(ctx, read); err != nil || d.Allow {
		t.Fatalf("after Revoke: allow %v %v", d.Allow, err)
	}
}

// RunHierarchy holds an engine that is an authz.Hierarchy to the shared model's parent links:
// connection:b sits in group:g, and a link set or deleted is seen by the next check.
func RunHierarchy(t *testing.T, setup Setup) {
	e := setup(t, Shared)
	h, ok := e.(authz.Hierarchy)
	if !ok {
		t.Fatalf("%T is not an authz.Hierarchy", e)
	}
	ctx := context.Background()
	g := authz.Entity{Type: "group", ID: "g"}
	parents := func(child authz.Entity) []authz.Entity {
		t.Helper()
		ps, err := h.Parents(ctx, child)
		if err != nil {
			t.Fatal(err)
		}
		out := make([]authz.Entity, len(ps))
		for i, p := range ps {
			out[i] = authz.Entity{Type: p.Type, ID: p.ID}
		}
		return out
	}
	reads := func(id string) bool {
		t.Helper()
		d, err := e.Check(ctx, authz.Request{Subject: user("bo"), Action: "connection.read", Resource: conn(id)})
		if err != nil {
			t.Fatal(err)
		}
		return d.Allow
	}
	if got := parents(conn("b")); !reflect.DeepEqual(got, []authz.Entity{g}) {
		t.Fatalf("Parents(connection:b) = %+v, want group:g", got)
	}
	if reads("c") {
		t.Fatal("bo reads connection:c before it sits in group:g")
	}
	for range 2 {
		if err := h.SetParent(ctx, conn("c"), g); err != nil {
			t.Fatal(err)
		}
	}
	if !reads("c") || !reflect.DeepEqual(parents(conn("c")), []authz.Entity{g}) {
		t.Fatalf("after SetParent: bo reads %v, parents %+v", reads("c"), parents(conn("c")))
	}
	for range 2 {
		if err := h.DeleteParent(ctx, conn("c"), g); err != nil {
			t.Fatal(err)
		}
	}
	if reads("c") || len(parents(conn("c"))) != 0 {
		t.Fatalf("after DeleteParent: bo reads %v, parents %+v", reads("c"), parents(conn("c")))
	}
}
