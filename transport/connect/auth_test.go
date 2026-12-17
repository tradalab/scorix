package connect

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/tradalab/scorix/kernel"
)

func ruled(t *testing.T, opt Options, rule kernel.Rule, fn func(context.Context, *wrapperspb.StringValue) (*wrapperspb.StringValue, error)) *connect.Client[wrapperspb.StringValue, wrapperspb.StringValue] {
	t.Helper()
	m := mux(t, opt)
	Unary(m, echo, rule, fn)
	srv := httptest.NewServer(m)
	t.Cleanup(srv.Close)
	return connect.NewClient[wrapperspb.StringValue, wrapperspb.StringValue](http.DefaultClient, srv.URL+echo, connect.WithProtoJSON())
}

func TestAnAnonymousRuleReachesTheAuthenticatorAndTheHandlerKnowsItsTransport(t *testing.T) {
	var anon bool
	var via kernel.Via
	auth := kernel.AuthenticatorFunc(func(ctx context.Context, c kernel.Call) (context.Context, error) {
		anon = c.Anonymous
		return kernel.WithPrincipal(ctx, kernel.Principal{Kind: kernel.Anonymous}), nil
	})
	c := ruled(t, Options{Auth: auth}, kernel.Rule{Anonymous: true}, func(ctx context.Context, in *wrapperspb.StringValue) (*wrapperspb.StringValue, error) {
		via = kernel.ViaFrom(ctx)
		return in, nil
	})
	if _, err := call(c, "", "hi"); err != nil {
		t.Fatal(err)
	}
	if !anon || via != kernel.ViaConnect {
		t.Fatalf("anonymous %v, via %q", anon, via)
	}
}

func TestStepUpAndConfirmationReachTheCallerAsTheirConnectCodes(t *testing.T) {
	bot := kernel.AuthenticatorFunc(func(ctx context.Context, c kernel.Call) (context.Context, error) {
		return kernel.WithPrincipal(ctx, kernel.Principal{Kind: kernel.Agent, ID: c.Header.Get("X-Who")}), nil
	})
	cases := []struct {
		auth kernel.Authenticator
		rule kernel.Rule
		want connect.Code
	}{
		{trustAll, kernel.Rule{Acr: "mfa"}, connect.CodeUnauthenticated},
		{bot, kernel.Rule{Effect: kernel.EffectMutating, Agent: kernel.AgentConfirm}, connect.CodeFailedPrecondition},
		{bot, kernel.Rule{Effect: kernel.EffectDestructive}, connect.CodePermissionDenied},
	}
	for _, c := range cases {
		_, err := call(ruled(t, Options{Auth: c.auth}, c.rule, ok), "x", "hi")
		if connect.CodeOf(err) != c.want {
			t.Errorf("%+v: %v, want %v", c.rule, err, c.want)
		}
	}
}
