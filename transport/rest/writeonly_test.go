package rest

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/tradalab/scorix/internal/redactpb"
	"github.com/tradalab/scorix/kernel"
)

var ownerOfA1 = kernel.PolicyFunc(func(ctx context.Context, _ kernel.Principal, _ string) error {
	f, ok := kernel.RequestFrom(ctx)
	if !ok {
		return errors.New("no request at admit time")
	}
	if id, _ := f.Field("id"); id != "a1" {
		return errors.New("only a1 is yours, not " + id)
	}
	return nil
})

func accounts(t *testing.T, opt Options, r Route) *httptest.Server {
	t.Helper()
	if opt.Auth == nil {
		opt.Auth = anyone
	}
	opt.Timeout = 5 * time.Second
	m, err := NewMux(opt)
	if err != nil {
		t.Fatal(err)
	}
	Handle(m, r, func(_ context.Context, in *redactpb.Account) (*redactpb.Account, error) {
		return &redactpb.Account{Id: in.Id, Name: "ops", Password: "hunter2", Owner: &redactpb.Owner{Team: "core", Token: "owner-token"}}, nil
	})
	srv := httptest.NewServer(m)
	t.Cleanup(srv.Close)
	return srv
}

func TestTheGateSeesTheRequestOnEveryTransport(t *testing.T) {
	srv := accounts(t, Options{Policy: ownerOfA1}, Route{Method: "PUT", Path: "/accounts/{id}", Body: "*", Rule: kernel.Rule{Permission: "account.write"}})
	if code, body := do(t, srv, "PUT", "/accounts/a1", `{"name":"x"}`, nil); code != 200 {
		t.Fatalf("a1: %d %s", code, body)
	}
	if code, body := do(t, srv, "PUT", "/accounts/b2", `{}`, nil); code != 403 || !strings.Contains(body, "not b2") {
		t.Fatalf("b2: %d %s", code, body)
	}
}

func TestAnUnauthenticatedCallerWithABadBodyIsStillUnauthenticated(t *testing.T) {
	deny := kernel.AuthenticatorFunc(func(context.Context, kernel.Call) (context.Context, error) {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("who are you"))
	})
	srv := accounts(t, Options{Auth: deny}, Route{Method: "POST", Path: "/accounts", Body: "*"})
	if code, body := do(t, srv, "POST", "/accounts", `{not json`, nil); code != 401 {
		t.Fatalf("%d %s", code, body)
	}
	srv = accounts(t, Options{}, Route{Method: "POST", Path: "/accounts", Body: "*"})
	if code, body := do(t, srv, "POST", "/accounts", `{not json`, nil); code != 400 {
		t.Fatalf("%d %s", code, body)
	}
}

func TestAWriteOnlyFieldNeverLeavesTheServer(t *testing.T) {
	srv := accounts(t, Options{}, Route{Method: "GET", Path: "/accounts/{id}"})
	code, body := do(t, srv, "GET", "/accounts/a1", "", nil)
	if code != 200 || strings.Contains(body, "hunter2") || strings.Contains(body, "owner-token") || !strings.Contains(body, `"team":"core"`) {
		t.Fatalf("%d %s", code, body)
	}
	if strings.Contains(body, "Set") {
		t.Fatalf("REST carries no <name>Set flag: %s", body)
	}
}
