package rest

import (
	"context"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/transport/internal/resourcetest"
	"github.com/tradalab/scorix/transport/internal/testpb"
)

var ana = kernel.Principal{Kind: kernel.User, ID: "ana"}

func signedIn(at time.Time) kernel.Authenticator {
	return as(ana, kernel.AuthInfo{AuthTime: at})
}

func docs(t *testing.T, opt Options, rule kernel.Rule, fn func(context.Context, *testpb.Thing) (*testpb.Docs, error)) *httptest.Server {
	t.Helper()
	if opt.Auth == nil {
		opt.Auth = signedIn(time.Now())
	}
	opt.Timeout = 5 * time.Second
	m, err := NewMux(opt)
	if err != nil {
		t.Fatal(err)
	}
	Handle(m, Route{Method: "GET", Path: "/docs/{id}", Procedure: "/acme.Docs/Get", Rule: rule}, fn)
	srv := httptest.NewServer(m)
	t.Cleanup(srv.Close)
	return srv
}

func none(context.Context, *testpb.Thing) (*testpb.Docs, error) { return &testpb.Docs{}, nil }

func TestAResourceRuleChecksTheRequestedResource(t *testing.T) {
	srv := docs(t, Options{Policy: &resourcetest.Policy{Grants: []string{"doc:1"}}}, resourcetest.Read, none)
	if code, body := do(t, srv, "GET", "/docs/1", "", nil); code != 200 {
		t.Fatalf("granted doc: %d %s", code, body)
	}
	if code, _ := do(t, srv, "GET", "/docs/2", "", nil); code != 403 {
		t.Fatalf("other doc: %d, want 403", code)
	}
}

func TestHideDeniedAnswersNotFound(t *testing.T) {
	srv := docs(t, Options{Policy: &resourcetest.Policy{}}, resourcetest.Hidden, none)
	if code, _ := do(t, srv, "GET", "/docs/2", "", nil); code != 404 {
		t.Fatalf("%d, want 404", code)
	}
}

func TestAMaxAgeRuleAsksForStepUpWhenTheSignInIsOld(t *testing.T) {
	rule := kernel.Rule{MaxAge: time.Minute}
	if code, _ := do(t, docs(t, Options{Auth: signedIn(time.Now().Add(-time.Hour))}, rule, none), "GET", "/docs/1", "", nil); code != 401 {
		t.Fatalf("old sign-in: %d, want 401", code)
	}
	if code, _ := do(t, docs(t, Options{Auth: signedIn(time.Now())}, rule, none), "GET", "/docs/1", "", nil); code != 200 {
		t.Fatalf("fresh sign-in: %d", code)
	}
}

func TestAListRuleHandsTheHandlerAFilter(t *testing.T) {
	var got kernel.Filter
	plan := kernel.Filter{Kind: kernel.FilterIDs, IDs: []string{"1", "3"}}
	srv := docs(t, Options{Policy: &resourcetest.Policy{Plan: plan}}, resourcetest.List, func(ctx context.Context, _ *testpb.Thing) (*testpb.Docs, error) {
		got, _ = kernel.FilterFrom(ctx)
		return &testpb.Docs{}, nil
	})
	do(t, srv, "GET", "/docs/x", "", nil)
	if got.Kind != plan.Kind || !slices.Equal(got.IDs, plan.IDs) {
		t.Fatalf("filter %+v, want %+v", got, plan)
	}
}

func TestAListThatCannotBePlannedIsFilteredAfterTheRead(t *testing.T) {
	pol := &resourcetest.Policy{Grants: []string{"doc:1", "doc:3"}, Plan: kernel.Filter{Kind: kernel.FilterCheck}}
	srv := docs(t, Options{Policy: pol}, resourcetest.List, func(context.Context, *testpb.Thing) (*testpb.Docs, error) {
		return &testpb.Docs{
			Children: []*testpb.Nested{{Name: "a"}},
			Docs:     []*testpb.Doc{{Id: "1"}, {Id: "2"}, {Id: "3"}},
		}, nil
	})
	code, body := do(t, srv, "GET", "/docs/x", "", nil)
	var out testpb.Docs
	if err := protojson.Unmarshal([]byte(body), &out); code != 200 || err != nil {
		t.Fatalf("%d %s %v", code, body, err)
	}
	var ids []string
	for _, d := range out.Docs {
		ids = append(ids, d.Id)
	}
	if !slices.Equal(ids, []string{"1", "3"}) || len(out.Children) != 1 || pol.Batches() != 1 {
		t.Fatalf("docs %v, children %d, batches %d", ids, len(out.Children), pol.Batches())
	}
}
