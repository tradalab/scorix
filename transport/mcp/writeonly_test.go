package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tradalab/scorix/internal/redactpb"
	"github.com/tradalab/scorix/kernel"
)

func accountTool(t *testing.T, pol kernel.Policy) *httptest.Server {
	t.Helper()
	m, err := NewMux(Options{Auth: ana, Policy: pol, Timeout: 5 * time.Second, Audit: (&audit{}).record, Name: "acme", Version: "1.0.0"})
	if err != nil {
		t.Fatal(err)
	}
	Register(m, Tool{Name: "accounts_get", Description: "Get an account.", Procedure: "/acme.Accounts/Get", InputSchema: json.RawMessage(`{"type":"object"}`), ReadOnly: true, Rule: kernel.Rule{Permission: "account.read", Effect: kernel.EffectReadonly}},
		func(_ context.Context, in *redactpb.Account) (*redactpb.Account, error) {
			return &redactpb.Account{Id: in.Id, Name: "ops", Password: "hunter2", Owner: &redactpb.Owner{Team: "core", Token: "owner-token"}}, nil
		})
	srv := httptest.NewServer(m)
	t.Cleanup(srv.Close)
	return srv
}

func TestTheGateSeesTheRequestOnEveryTransport(t *testing.T) {
	pol := kernel.PolicyFunc(func(ctx context.Context, _ kernel.Principal, _ string) error {
		f, ok := kernel.RequestFrom(ctx)
		if !ok {
			return errors.New("no request at admit time")
		}
		if id, _ := f.Field("id"); id != "a1" {
			return errors.New("only a1 is yours, not " + id)
		}
		return nil
	})
	srv := accountTool(t, pol)
	_, out := post(t, srv, "ana", call("accounts_get", `{"id":"a1"}`))
	if res := out["result"].(map[string]any); res["isError"] != nil {
		t.Fatalf("a1: %v", res)
	}
	_, out = post(t, srv, "ana", call("accounts_get", `{"id":"b2"}`))
	if res := out["result"].(map[string]any); res["isError"] != true || !strings.Contains(fmt.Sprint(res["content"]), "not b2") {
		t.Fatalf("b2: %v", res)
	}
}

func TestAWriteOnlyFieldNeverLeavesTheServer(t *testing.T) {
	_, out := post(t, accountTool(t, kernel.PolicyFunc(func(context.Context, kernel.Principal, string) error { return nil })), "ana", call("accounts_get", `{"id":"a1"}`))
	res := out["result"].(map[string]any)
	if s := fmt.Sprint(res); strings.Contains(s, "hunter2") || strings.Contains(s, "owner-token") || !strings.Contains(s, "core") {
		t.Fatalf("result = %v", res)
	}
}
