package mcp

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/pat"
	"github.com/tradalab/scorix/transport/internal/testpb"
)

type readOnlyTokens struct{}

func (readOnlyTokens) Lookup(context.Context, [32]byte) (pat.Grant, error) {
	return pat.Grant{Principal: kernel.Principal{Kind: kernel.User, ID: "ana"}, Scopes: []string{"doc.read"}}, nil
}

func (readOnlyTokens) Used(context.Context, [32]byte, time.Time) {}

func TestATokensScopesHoldOnEveryTransport(t *testing.T) {
	token, _, err := pat.New("scx")
	if err != nil {
		t.Fatal(err)
	}
	everything := kernel.PolicyFunc(func(context.Context, kernel.Principal, string) error { return nil })
	m, err := NewMux(Options{Auth: pat.Authenticator{Prefix: "scx", Store: readOnlyTokens{}}, Timeout: time.Second, Audit: func(context.Context, Event) {}, Policy: everything})
	if err != nil {
		t.Fatal(err)
	}
	ran := map[string]bool{}
	tool := func(name, perm string, effect kernel.Effect) {
		Register(m, Tool{Name: name, Description: name, Procedure: "/acme.Docs/" + name, InputSchema: json.RawMessage(`{"type":"object"}`),
			Rule: kernel.Rule{Permission: perm, Effect: effect}},
			func(context.Context, *testpb.Thing) (*testpb.Thing, error) {
				ran[name] = true
				return &testpb.Thing{}, nil
			})
	}
	tool("docs_read", "doc.read", kernel.EffectReadonly)
	tool("docs_write", "doc.write", kernel.EffectMutating)
	srv := httptest.NewServer(m)
	t.Cleanup(srv.Close)
	if _, out := post(t, srv, token, call("docs_read", `{}`)); out["result"].(map[string]any)["isError"] != nil || !ran["docs_read"] {
		t.Fatalf("a read-only token could not read: %v", out)
	}
	_, out := post(t, srv, token, call("docs_write", `{}`))
	res := out["result"].(map[string]any)
	if ran["docs_write"] || res["isError"] != true || !strings.Contains(res["content"].([]any)[0].(map[string]any)["text"].(string), "doc.write") {
		t.Fatalf("a read-only token made a mutating call: %v", res)
	}
}
