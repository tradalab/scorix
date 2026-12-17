package rest

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/transport/internal/testpb"
)

func as(p kernel.Principal, info kernel.AuthInfo) kernel.Authenticator {
	return kernel.AuthenticatorFunc(func(ctx context.Context, _ kernel.Call) (context.Context, error) {
		return kernel.WithAuthInfo(kernel.WithPrincipal(ctx, p), info), nil
	})
}

func raw(t *testing.T, srv *httptest.Server) *http.Response {
	t.Helper()
	res, err := http.Get(srv.URL + "/x")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	return res
}

func TestAnAnonymousRuleTellsTheAuthenticatorLikeAnAnonymousRoute(t *testing.T) {
	var seen bool
	auth := kernel.AuthenticatorFunc(func(ctx context.Context, c kernel.Call) (context.Context, error) {
		seen = c.Anonymous
		return kernel.WithPrincipal(ctx, kernel.Principal{Kind: kernel.Anonymous}), nil
	})
	do(t, serve(t, Options{Auth: auth}, Route{Method: "GET", Path: "/x", Rule: kernel.Rule{Anonymous: true}}, echo), "GET", "/x", "", nil)
	if !seen {
		t.Fatal("Call.Anonymous was false for a rule marked anonymous")
	}
}

func TestTheHandlerKnowsTheCallCameOverREST(t *testing.T) {
	var via kernel.Via
	do(t, serve(t, Options{}, Route{Method: "GET", Path: "/x"}, func(ctx context.Context, in *testpb.Thing) (*testpb.Thing, error) {
		via = kernel.ViaFrom(ctx)
		return in, nil
	}), "GET", "/x", "", nil)
	if via != kernel.ViaREST {
		t.Fatalf("via = %q", via)
	}
}

func TestAWeakSignInGetsTheStepUpChallengeOfRFC9470(t *testing.T) {
	ana := kernel.Principal{Kind: kernel.User, ID: "ana"}
	route := Route{Method: "GET", Path: "/x", Rule: kernel.Rule{Acr: "mfa"}}
	res := raw(t, serve(t, Options{Auth: as(ana, kernel.AuthInfo{Amr: []string{"pwd"}})}, route, echo))
	want := `Bearer error="insufficient_user_authentication", acr_values="mfa"`
	if res.StatusCode != 401 || res.Header.Get("WWW-Authenticate") != want {
		t.Fatalf("%d %q", res.StatusCode, res.Header.Get("WWW-Authenticate"))
	}
	if res := raw(t, serve(t, Options{Auth: as(ana, kernel.AuthInfo{Amr: []string{"mfa"}})}, route, echo)); res.StatusCode != 200 {
		t.Fatalf("a strong sign-in got %d", res.StatusCode)
	}
}

func TestAMaxAgeOnlyStepUpChallengeNamesMaxAgeAndNoEmptyAcrValues(t *testing.T) {
	old := kernel.AuthInfo{AuthTime: time.Now().Add(-time.Hour)}
	route := Route{Method: "GET", Path: "/x", Rule: kernel.Rule{MaxAge: 15 * time.Minute}}
	res := raw(t, serve(t, Options{Auth: as(kernel.Principal{Kind: kernel.User, ID: "ana"}, old)}, route, echo))
	want := `Bearer error="insufficient_user_authentication", max_age=900`
	if res.StatusCode != 401 || res.Header.Get("WWW-Authenticate") != want {
		t.Fatalf("%d %q", res.StatusCode, res.Header.Get("WWW-Authenticate"))
	}
}

func TestAnAgentIsRefusedAChangeAndAskedToConfirmWhereTheContractSaysSo(t *testing.T) {
	bot := as(kernel.Principal{Kind: kernel.Agent, ID: "claude"}, kernel.AuthInfo{})
	write := Route{Method: "GET", Path: "/x", Rule: kernel.Rule{Effect: kernel.EffectMutating}}
	if res := raw(t, serve(t, Options{Auth: bot}, write, echo)); res.StatusCode != 403 {
		t.Errorf("default: %d", res.StatusCode)
	}
	write.Rule.Agent = kernel.AgentConfirm
	if res := raw(t, serve(t, Options{Auth: bot}, write, echo)); res.StatusCode != 400 || res.Header.Get("WWW-Authenticate") != "" {
		t.Errorf("confirm: %d", res.StatusCode)
	}
}

func TestAnyUnauthenticatedRefusalCarriesABearerChallenge(t *testing.T) {
	if got := Challenge(connect.NewError(connect.CodeUnauthenticated, errors.New("bad token"))); got != "Bearer" {
		t.Fatalf("%q", got)
	}
	if got := Challenge(connect.NewError(connect.CodePermissionDenied, errors.New("no"))); got != "" {
		t.Fatalf("%q", got)
	}
}
