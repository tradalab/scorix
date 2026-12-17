package casbin

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/authz/authztest"
)

func shared(t *testing.T) *Engine {
	t.Helper()
	e, err := NewFromFiles("testdata/model.conf", "testdata/policy.csv")
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestTheSharedModelHoldsThroughEveryCapability(t *testing.T) {
	authztest.Run(t, func(t *testing.T, _ authztest.Model) authz.Engine { return shared(t) })
}

func TestAParentLinkWrittenAsAG2RowReachesTheChild(t *testing.T) {
	authztest.RunHierarchy(t, func(t *testing.T, _ authztest.Model) authz.Engine { return shared(t) })
}

func TestThePolicyFileHoldsTheSharedModel(t *testing.T) {
	e := shared(t)
	got, err := e.e.GetPolicy()
	if err != nil {
		t.Fatal(err)
	}
	var want [][]string
	for _, tu := range authztest.Shared.Tuples {
		want = append(want, []string{name(tu.Subject, ""), name(tu.Resource, ""), tu.Relation})
	}
	if !slices.EqualFunc(got, want, slices.Equal) {
		t.Errorf("p rows %v, want %v", got, want)
	}
	parents, _ := e.e.GetNamedGroupingPolicy("g2")
	var wantParents [][]string
	for _, p := range authztest.Shared.Parents {
		wantParents = append(wantParents, []string{name(p.Child, ""), name(p.Parent, "")})
	}
	if !slices.EqualFunc(parents, wantParents, slices.Equal) {
		t.Errorf("g2 rows %v, want %v", parents, wantParents)
	}
	grants, _ := e.e.GetNamedGroupingPolicy("g3")
	var wantGrants [][]string
	for _, r := range authztest.Shared.Roles {
		for _, p := range r.Permissions {
			wantGrants = append(wantGrants, []string{r.Name, p})
		}
	}
	if !slices.EqualFunc(grants, wantGrants, slices.Equal) {
		t.Errorf("g3 rows %v, want %v", grants, wantGrants)
	}
}

func TestATeamGrantReachesItsMembers(t *testing.T) {
	e := shared(t)
	ctx := context.Background()
	if _, err := e.e.AddGroupingPolicy("user:cy", "team:ops"); err != nil {
		t.Fatal(err)
	}
	team := authz.Entity{Type: "team", ID: "ops"}
	if err := e.Grant(ctx, authz.Tuple{Subject: team, Relation: "admin", Resource: authz.Entity{Type: "connection", ID: "c"}}); err != nil {
		t.Fatal(err)
	}
	d, err := e.Check(ctx, authz.Request{Subject: authz.Entity{Type: "user", ID: "cy"}, Action: "connection.write", Resource: authz.Entity{Type: "connection", ID: "c"}})
	if err != nil || !d.Allow {
		t.Fatalf("cy through team ops: allow %v %v", d.Allow, err)
	}
	ids, _, err := e.List(ctx, authz.Entity{Type: "user", ID: "cy"}, "connection.write", "connection", authz.Page{})
	if err != nil || !slices.Equal(ids, []string{"c"}) {
		t.Fatalf("List(cy) = %v %v, want [c]", ids, err)
	}
}

func TestTuplesPagesByOffset(t *testing.T) {
	e := shared(t)
	first, next, err := e.Tuples(context.Background(), authz.TupleQuery{Page: authz.Page{Limit: 1}})
	if err != nil || len(first) != 1 || next != "1" {
		t.Fatalf("first page %+v %q %v", first, next, err)
	}
	second, next, err := e.Tuples(context.Background(), authz.TupleQuery{Page: authz.Page{Token: next, Limit: 1}})
	if err != nil || len(second) != 1 || next != "" || second[0].Subject.ID == first[0].Subject.ID {
		t.Fatalf("second page %+v %q %v", second, next, err)
	}
}

func TestACanceledContextDecidesNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := shared(t).Check(ctx, authz.Request{Subject: authz.Entity{ID: "ana"}, Action: "connection.read", Resource: authz.Entity{Type: "connection", ID: "a"}}); err == nil {
		t.Fatal("Check on a canceled context did not fail")
	}
}

func TestNewRefusesANilEnforcer(t *testing.T) {
	if _, err := New(Options{}); err == nil {
		t.Fatal("New(Options{}) did not fail")
	}
}

func TestAnExpiringGrantIsRefusedSinceACasbinRowCannotExpire(t *testing.T) {
	e := shared(t)
	tu := authz.Tuple{Subject: authz.Entity{Type: "user", ID: "zed"}, Relation: "admin", Resource: authz.Entity{Type: "connection", ID: "z"}, Expires: time.Now().Add(time.Hour)}
	if err := e.Grant(context.Background(), tu); !errors.Is(err, authz.ErrNoExpiry) {
		t.Fatalf("Grant = %v, want ErrNoExpiry", err)
	}
	ts, _, err := e.Tuples(context.Background(), authz.TupleQuery{Subject: tu.Subject})
	if err != nil || len(ts) != 0 {
		t.Fatalf("Tuples = %+v %v, want the refused grant unwritten", ts, err)
	}
}
