package mcp

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/transport/internal/resourcetest"
	"github.com/tradalab/scorix/transport/internal/testpb"
)

func signedIn(at time.Time) kernel.Authenticator {
	return kernel.AuthenticatorFunc(func(ctx context.Context, _ kernel.Call) (context.Context, error) {
		return kernel.WithAuthInfo(kernel.WithPrincipal(ctx, kernel.Principal{Kind: kernel.User, ID: "ana"}), kernel.AuthInfo{AuthTime: at}), nil
	})
}

func docs(t *testing.T, opt Options, rule kernel.Rule, fn func(context.Context, *testpb.Thing) (*testpb.Docs, error)) func(id string) (map[string]any, string) {
	t.Helper()
	if opt.Auth == nil {
		opt.Auth = signedIn(time.Now())
	}
	opt.Timeout = 5 * time.Second
	opt.Audit = func(context.Context, Event) {}
	m, err := NewMux(opt)
	if err != nil {
		t.Fatal(err)
	}
	Register(m, Tool{Name: "docs_get", Description: "Get docs.", Procedure: "/acme.Docs/Get", InputSchema: json.RawMessage(`{"type":"object"}`), Rule: rule}, fn)
	srv := httptest.NewServer(m)
	t.Cleanup(srv.Close)
	return func(id string) (map[string]any, string) {
		_, out := post(t, srv, "ana", call("docs_get", `{"id":"`+id+`"}`))
		if rpcErr, ok := out["error"].(map[string]any); ok {
			return nil, rpcErr["message"].(string)
		}
		result, _ := out["result"].(map[string]any)
		if result["isError"] == true {
			content := result["content"].([]any)
			return nil, content[0].(map[string]any)["text"].(string)
		}
		structured, _ := result["structuredContent"].(map[string]any)
		return structured, ""
	}
}

func none(context.Context, *testpb.Thing) (*testpb.Docs, error) { return &testpb.Docs{}, nil }

func TestAResourceRuleChecksTheRequestedResource(t *testing.T) {
	get := docs(t, Options{Policy: &resourcetest.Policy{Grants: []string{"doc:1"}}}, resourcetest.Read, none)
	if _, refusal := get("1"); refusal != "" {
		t.Fatalf("granted doc: %s", refusal)
	}
	if _, refusal := get("2"); !strings.Contains(refusal, resourcetest.Permission) {
		t.Fatalf("other doc: %q", refusal)
	}
}

func TestHideDeniedAnswersNotFound(t *testing.T) {
	get := docs(t, Options{Policy: &resourcetest.Policy{}}, resourcetest.Hidden, none)
	if _, refusal := get("2"); refusal != "no such doc" {
		t.Fatalf("%q, want no such doc", refusal)
	}
}

func TestAMaxAgeRuleAsksForStepUpWhenTheSignInIsOld(t *testing.T) {
	rule := kernel.Rule{MaxAge: time.Minute}
	if _, refusal := docs(t, Options{Auth: signedIn(time.Now().Add(-time.Hour))}, rule, none)("1"); !strings.Contains(refusal, "sign-in within") {
		t.Fatalf("old sign-in: %q", refusal)
	}
	if _, refusal := docs(t, Options{Auth: signedIn(time.Now())}, rule, none)("1"); refusal != "" {
		t.Fatalf("fresh sign-in: %s", refusal)
	}
}

func TestAListRuleHandsTheHandlerAFilter(t *testing.T) {
	var got kernel.Filter
	plan := kernel.Filter{Kind: kernel.FilterIDs, IDs: []string{"1", "3"}}
	get := docs(t, Options{Policy: &resourcetest.Policy{Plan: plan}}, resourcetest.List, func(ctx context.Context, _ *testpb.Thing) (*testpb.Docs, error) {
		got, _ = kernel.FilterFrom(ctx)
		return &testpb.Docs{}, nil
	})
	if _, refusal := get(""); refusal != "" {
		t.Fatal(refusal)
	}
	if got.Kind != plan.Kind || !slices.Equal(got.IDs, plan.IDs) {
		t.Fatalf("filter %+v, want %+v", got, plan)
	}
}

func TestAListThatCannotBePlannedIsFilteredAfterTheRead(t *testing.T) {
	pol := &resourcetest.Policy{Grants: []string{"doc:1", "doc:3"}, Plan: kernel.Filter{Kind: kernel.FilterCheck}}
	get := docs(t, Options{Policy: pol}, resourcetest.List, func(context.Context, *testpb.Thing) (*testpb.Docs, error) {
		return &testpb.Docs{
			Children: []*testpb.Nested{{Name: "a"}},
			Docs:     []*testpb.Doc{{Id: "1"}, {Id: "2"}, {Id: "3"}},
		}, nil
	})
	out, refusal := get("")
	if refusal != "" {
		t.Fatal(refusal)
	}
	var ids []any
	for _, d := range out["docs"].([]any) {
		ids = append(ids, d.(map[string]any)["id"])
	}
	if !slices.Equal(ids, []any{"1", "3"}) || len(out["children"].([]any)) != 1 || pol.Batches() != 1 {
		t.Fatalf("docs %v, children %v, batches %d", ids, out["children"], pol.Batches())
	}
}
