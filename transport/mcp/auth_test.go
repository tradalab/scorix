package mcp

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/transport/internal/testpb"
)

func TestTheToolKnowsTheCallCameOverMCP(t *testing.T) {
	var via kernel.Via
	srv, _ := serve(t, Options{}, func(ctx context.Context, in *testpb.Thing) (*testpb.Thing, error) {
		via = kernel.ViaFrom(ctx)
		return in, nil
	})
	post(t, srv, "ana", call("things_get", `{"id":"x"}`))
	if via != kernel.ViaMCP {
		t.Fatalf("via = %q", via)
	}
}

func TestAnAnonymousRuleReachesTheAuthenticatorOverMCPAsOnEveryTransport(t *testing.T) {
	var asked kernel.Call
	auth := kernel.AuthenticatorFunc(func(ctx context.Context, c kernel.Call) (context.Context, error) {
		asked = c
		return kernel.WithPrincipal(ctx, kernel.Principal{Kind: kernel.Anonymous}), nil
	})
	m, err := NewMux(Options{Auth: auth, Timeout: time.Second, Audit: func(context.Context, Event) {}})
	if err != nil {
		t.Fatal(err)
	}
	open := thing
	open.Rule = kernel.Rule{Anonymous: true}
	Register(m, open, echo)
	srv := httptest.NewServer(m)
	defer srv.Close()
	post(t, srv, "", call("things_get", `{"id":"x"}`))
	if asked.Procedure != thing.Procedure || !asked.Anonymous {
		t.Fatalf("the authenticator was asked %+v", asked)
	}
}
