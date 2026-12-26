package connect

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/tradalab/scorix/kernel"
)

func perMinute(calls int, per kernel.RatePer) kernel.Rule {
	return kernel.Rule{Rates: []kernel.Rate{{Calls: calls, Window: time.Minute, Per: per}}}
}

func limited(t *testing.T, auth kernel.Authenticator, rule kernel.Rule) *connect.Client[wrapperspb.StringValue, wrapperspb.StringValue] {
	t.Helper()
	m := mux(t, Options{Auth: auth, Limiter: kernel.NewMemoryLimiter()})
	Unary(m, echo, rule, func(_ context.Context, in *wrapperspb.StringValue) (*wrapperspb.StringValue, error) { return in, nil })
	srv := httptest.NewServer(m)
	t.Cleanup(srv.Close)
	return connect.NewClient[wrapperspb.StringValue, wrapperspb.StringValue](srv.Client(), srv.URL+echo)
}

func TestACallOverItsRateIsRefusedWithWhenToRetry(t *testing.T) {
	c := limited(t, trustAll, perMinute(2, kernel.PerCaller))
	for range 2 {
		if _, err := call(c, "ana", "x"); err != nil {
			t.Fatal(err)
		}
	}
	_, err := call(c, "ana", "x")
	ce, _ := err.(*connect.Error)
	if connect.CodeOf(err) != connect.CodeResourceExhausted || ce.Meta().Get("Retry-After") != "30" {
		t.Fatalf("the third call = %v with %v, want resource_exhausted after 30s", err, ce.Meta())
	}
	if _, err := call(c, "bo", "x"); err != nil {
		t.Errorf("another caller is refused too: %v", err)
	}
}

func TestAnAddressRateCountsCallsThatFailToSignIn(t *testing.T) {
	tried := 0
	refuse := kernel.AuthenticatorFunc(func(context.Context, kernel.Call) (context.Context, error) {
		tried++
		return nil, connect.NewError(connect.CodeUnauthenticated, nil)
	})
	c := limited(t, refuse, perMinute(1, kernel.PerAddress))
	_, _ = call(c, "ana", "x")
	if _, err := call(c, "bo", "x"); connect.CodeOf(err) != connect.CodeResourceExhausted || tried != 1 {
		t.Errorf("a second guess = %v after %d checks, want it refused before the check", err, tried)
	}
}

func TestARateWithNoLimiterPanicsAtRegistration(t *testing.T) {
	defer func() {
		if p, _ := recover().(string); !strings.Contains(p, "no Limiter") {
			t.Errorf("panic = %q", p)
		}
	}()
	Unary(mux(t, Options{Auth: trustAll}), echo, perMinute(1, kernel.PerAll), func(_ context.Context, in *wrapperspb.StringValue) (*wrapperspb.StringValue, error) { return in, nil })
}
