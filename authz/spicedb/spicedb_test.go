package spicedb

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	v1 "github.com/authzed/authzed-go/proto/authzed/api/v1"

	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/authz/authztest"
	"github.com/tradalab/scorix/kernel"
)

func user(id string) authz.Entity { return authz.Entity{Type: "user", ID: id} }

var connA = authz.Entity{Type: "connection", ID: "a"}

func TestTheSharedModelHoldsThroughEveryCapabilityOnAFake(t *testing.T) {
	authztest.Run(t, func(t *testing.T, m authztest.Model) authz.Engine { return serve(t, newFake(m), Options{}) })
}

func TestAParentLinkWrittenAsARelationshipReachesTheChild(t *testing.T) {
	authztest.RunHierarchy(t, func(t *testing.T, m authztest.Model) authz.Engine { return serve(t, newFake(m), Options{}) })
}

func TestAConditionalPermissionIsADenial(t *testing.T) {
	f := newFake(authztest.Shared)
	f.conditional["ana"] = true
	e := serve(t, f, Options{})
	req := authz.Request{Subject: user("ana"), Action: "connection.read", Resource: connA}
	d, err := e.Check(context.Background(), req)
	if err != nil || d.Allow || d.Reason != "spicedb_conditional" {
		t.Fatalf("Check = %+v %v", d, err)
	}
	ds, err := e.CheckMany(context.Background(), []authz.Request{req})
	if err != nil || len(ds) != 1 || ds[0].Allow {
		t.Fatalf("CheckMany = %+v %v", ds, err)
	}
}

func TestAnUnknownPermissionIsADenialNotAnError(t *testing.T) {
	e := serve(t, newFake(authztest.Shared), Options{})
	d, err := e.Check(context.Background(), authz.Request{Subject: user("ana"), Action: "connection.delete", Resource: connA})
	if err != nil || d.Allow || d.Reason != "spicedb_unknown_permission" {
		t.Fatalf("Check = %+v %v", d, err)
	}
}

func TestAWrongPresharedKeyIsAnError(t *testing.T) {
	e := serve(t, newFake(authztest.Shared), Options{Token: "wrong"})
	if d, err := e.Check(context.Background(), authz.Request{Subject: user("ana"), Action: "connection.read", Resource: connA}); err == nil || d.Allow {
		t.Fatalf("Check with a wrong key = %+v %v", d, err)
	}
}

func TestReadsAfterAWriteAreAtLeastAsFreshAsIt(t *testing.T) {
	f := newFake(authztest.Shared)
	e := serve(t, f, Options{})
	ctx := context.Background()
	req := authz.Request{Subject: user("ana"), Action: "connection.read", Resource: connA}
	if _, err := e.Check(ctx, req); err != nil {
		t.Fatal(err)
	}
	if err := e.Grant(ctx, authz.Tuple{Subject: user("cy"), Relation: "reader", Resource: connA}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Check(ctx, req); err != nil {
		t.Fatal(err)
	}
	if f.seen[0].GetMinimizeLatency() != true {
		t.Errorf("first read asked %v, want minimize_latency", f.seen[0])
	}
	if got := f.seen[1].GetAtLeastAsFresh().GetToken(); got != "zz" {
		t.Errorf("read after the write asked at_least_as_fresh %q, want the written token", got)
	}
}

func TestFullyConsistentIsAskedForEveryRead(t *testing.T) {
	f := newFake(authztest.Shared)
	e := serve(t, f, Options{Consistency: FullyConsistent})
	if _, err := e.Check(context.Background(), authz.Request{Subject: user("ana"), Action: "connection.read", Resource: connA}); err != nil {
		t.Fatal(err)
	}
	if !f.seen[0].GetFullyConsistent() {
		t.Errorf("asked %v, want fully_consistent", f.seen[0])
	}
}

func TestNewRefusesAnUnknownConsistencyAndAMissingEndpoint(t *testing.T) {
	if _, err := New(Options{}); err == nil {
		t.Error("New without an endpoint did not fail")
	}
	if _, err := New(Options{Endpoint: "localhost:1", Consistency: "eventual"}); err == nil {
		t.Error("New with an unknown consistency did not fail")
	}
}

func TestAnActionBecomesAPermissionName(t *testing.T) {
	for in, want := range map[string]string{"connection.read": "connection_read", "Group.Read-All": "group_read_all"} {
		if got := Permission(in); got != want {
			t.Errorf("Permission(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestATeamSubjectIsWrittenWithItsMemberRelation(t *testing.T) {
	s := subject(authz.Entity{Type: "team", ID: "ops"})
	if s.GetObject().GetObjectType() != "team" || s.GetOptionalRelation() != "member" {
		t.Fatalf("team subject = %v", s)
	}
	if s := subject(authz.Entity{ID: "ana"}); s.GetObject().GetObjectType() != "user" || s.GetOptionalRelation() != "" {
		t.Fatalf("untyped subject = %v", s)
	}
}

func parseRelationship(line string) (*v1.Relationship, error) {
	res, sub, ok := strings.Cut(line, "@")
	if !ok {
		return nil, fmt.Errorf("%q has no @", line)
	}
	obj, rel, ok := strings.Cut(res, "#")
	if !ok {
		return nil, fmt.Errorf("%q has no relation", line)
	}
	rt, rid, _ := strings.Cut(obj, ":")
	subObj, subRel, _ := strings.Cut(sub, "#")
	st, sid, _ := strings.Cut(subObj, ":")
	return &v1.Relationship{
		Resource: &v1.ObjectReference{ObjectType: rt, ObjectId: rid},
		Relation: rel,
		Subject:  &v1.SubjectReference{Object: &v1.ObjectReference{ObjectType: st, ObjectId: sid}, OptionalRelation: subRel},
	}, nil
}

func relationshipsFile(t *testing.T) []*v1.Relationship {
	t.Helper()
	f, err := os.Open("testdata/relationships.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var out []*v1.Relationship
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "//") {
			continue
		}
		r, err := parseRelationship(line)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func TestTheRelationshipsFileHoldsTheSharedModel(t *testing.T) {
	var got, want []string
	for _, r := range relationshipsFile(t) {
		got = append(got, fmt.Sprintf("%s:%s#%s@%s:%s", r.Resource.ObjectType, r.Resource.ObjectId, r.Relation, r.Subject.Object.ObjectType, r.Subject.Object.ObjectId))
	}
	for _, tu := range authztest.Shared.Tuples {
		want = append(want, fmt.Sprintf("%s:%s#%s@%s:%s", tu.Resource.Type, tu.Resource.ID, tu.Relation, tu.Subject.Type, tu.Subject.ID))
	}
	for _, p := range authztest.Shared.Parents {
		want = append(want, fmt.Sprintf("%s:%s#parent@%s:%s", p.Child.Type, p.Child.ID, p.Parent.Type, p.Parent.ID))
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("relationships %v, want %v", got, want)
	}
}

func TestAnExpiringGrantIsWrittenWithSpiceDBRelationshipExpiration(t *testing.T) {
	e := serve(t, newFake(authztest.Model{}), Options{})
	ctx := context.Background()
	until := time.Now().Add(time.Hour).Truncate(time.Microsecond)
	if err := e.Grant(ctx, authz.Tuple{Subject: user("ana"), Relation: "reader", Resource: connA, Expires: until}); err != nil {
		t.Fatal(err)
	}
	ts, _, err := e.Tuples(ctx, authz.TupleQuery{Resource: connA})
	if err != nil || len(ts) != 1 || !ts[0].Expires.Equal(until) {
		t.Fatalf("Tuples = %+v %v, want the grant until %v", ts, err, until)
	}
}

func TestLookupResourcesSendsTheCallContextAsCaveatContext(t *testing.T) {
	f := newFake(authztest.Shared)
	e := serve(t, f, Options{})
	ctx := kernel.Enter(kernel.WithVia(context.Background(), kernel.ViaMCP), "/acme.Docs/List", kernel.Principal{Kind: kernel.User, ID: "ana"})
	if _, _, err := e.List(ctx, user("ana"), "connection.read", "connection", authz.Page{}); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.lookedUp) != 1 {
		t.Fatalf("%d lookups", len(f.lookedUp))
	}
	c := f.lookedUp[0].GetContext().AsMap()
	if c["procedure"] != "/acme.Docs/List" || c["via"] != string(kernel.ViaMCP) {
		t.Fatalf("context %v", c)
	}
}

func TestAPermissionWithoutAResourceIsAskedOnGlobal(t *testing.T) {
	if got := serve(t, newFake(authztest.Shared), Options{}).asked(authz.Entity{}); got.ObjectType != "global" || got.ObjectId != "global" {
		t.Errorf("asked about %v, want global:global", got)
	}
	own := serve(t, newFake(authztest.Shared), Options{Global: authz.Entity{Type: "app", ID: "main"}})
	if got := own.asked(authz.Entity{}); got.ObjectType != "app" || got.ObjectId != "main" {
		t.Errorf("asked about %v, want app:main", got)
	}
	if got := own.asked(connA); got.ObjectId != "a" {
		t.Errorf("a named resource was replaced by %v", got)
	}
}
