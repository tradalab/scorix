package spicedb

import (
	"context"
	"os"
	"testing"
	"time"

	v1 "github.com/authzed/authzed-go/proto/authzed/api/v1"

	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/authz/authztest"
)

func live(t *testing.T) *Engine {
	t.Helper()
	if os.Getenv("SCORIX_TEST_AUTHZ_IT") != "1" {
		t.Skip("SCORIX_TEST_AUTHZ_IT is not 1")
	}
	endpoint := os.Getenv("SCORIX_TEST_SPICEDB")
	if endpoint == "" {
		endpoint = "localhost:55610"
	}
	token := os.Getenv("SCORIX_TEST_SPICEDB_TOKEN")
	if token == "" {
		token = "test"
	}
	e, err := New(Options{Endpoint: endpoint, Token: token, Insecure: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Close() })
	schema, err := os.ReadFile("testdata/schema.zed")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	resp, err := v1.NewSchemaServiceClient(e.conn).WriteSchema(ctx, &v1.WriteSchemaRequest{Schema: string(schema)})
	if err != nil {
		t.Fatal(err)
	}
	e.wrote(resp.GetWrittenAt())
	var updates []*v1.RelationshipUpdate
	for _, r := range relationshipsFile(t) {
		updates = append(updates, &v1.RelationshipUpdate{Operation: v1.RelationshipUpdate_OPERATION_TOUCH, Relationship: r})
	}
	written, err := e.c.WriteRelationships(ctx, &v1.WriteRelationshipsRequest{Updates: updates})
	if err != nil {
		t.Fatal(err)
	}
	e.wrote(written.GetWrittenAt())
	return e
}

func TestTheSharedModelHoldsThroughEveryCapabilityOnSpiceDB(t *testing.T) {
	authztest.Run(t, func(t *testing.T, _ authztest.Model) authz.Engine { return live(t) })
}

func TestSpiceDBAnswersAnUnknownPermissionAsADenial(t *testing.T) {
	e := live(t)
	d, err := e.Check(context.Background(), authz.Request{Subject: user("ana"), Action: "connection.delete", Resource: connA})
	if err != nil || d.Allow || d.Reason != "spicedb_unknown_permission" {
		t.Fatalf("Check = %+v %v", d, err)
	}
	ids, _, err := e.List(context.Background(), user("ana"), "connection.delete", "connection", authz.Page{})
	if err != nil || len(ids) != 0 {
		t.Fatalf("List = %v %v", ids, err)
	}
}

func TestATeamGrantOnSpiceDBReachesItsMembers(t *testing.T) {
	e := live(t)
	ctx := context.Background()
	team := authz.Entity{Type: "team", ID: "ops"}
	member := authz.Tuple{Subject: user("cy"), Relation: "member", Resource: team}
	grant := authz.Tuple{Subject: team, Relation: "admin", Resource: authz.Entity{Type: "connection", ID: "t"}}
	for _, tu := range []authz.Tuple{member, grant} {
		if err := e.Grant(ctx, tu); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_ = e.Revoke(ctx, grant)
		_ = e.Revoke(ctx, member)
	})
	d, err := e.Check(ctx, authz.Request{Subject: user("cy"), Action: "connection.write", Resource: grant.Resource})
	if err != nil || !d.Allow {
		t.Fatalf("cy through team ops: %+v %v", d, err)
	}
}

func TestAnExpiringGrantOnSpiceDBAllowsUntilItsExpiryAndNotAfter(t *testing.T) {
	e := live(t)
	ctx := context.Background()
	conn := authz.Entity{Type: "connection", ID: "expiring"}
	until := time.Now().Add(3 * time.Second).Truncate(time.Second)
	grant := authz.Tuple{Subject: user("dee"), Relation: "reader", Resource: conn, Expires: until}
	if err := e.Grant(ctx, grant); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Revoke(ctx, grant) })
	read := authz.Request{Subject: user("dee"), Action: "connection.read", Resource: conn}
	if d, err := e.Check(ctx, read); err != nil || !d.Allow {
		t.Fatalf("before the expiry: %+v %v", d, err)
	}
	ts, _, err := e.Tuples(ctx, authz.TupleQuery{Resource: conn})
	if err != nil || len(ts) != 1 || !ts[0].Expires.Equal(until) {
		t.Fatalf("Tuples = %+v %v, want the grant until %v", ts, err, until)
	}
	time.Sleep(time.Until(until) + time.Second)
	if d, err := e.Check(ctx, read); err != nil || d.Allow {
		t.Fatalf("after the expiry: %+v %v", d, err)
	}
	if ids, _, err := e.List(ctx, user("dee"), "connection.read", "connection", authz.Page{}); err != nil || len(ids) != 0 {
		t.Fatalf("List after the expiry = %v %v", ids, err)
	}
}
