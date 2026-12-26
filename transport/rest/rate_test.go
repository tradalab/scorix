package rest

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/tradalab/scorix/kernel"
)

func TestARouteOverItsRateAnswers429WithRetryAfter(t *testing.T) {
	r := Route{Method: "GET", Path: "/things", Procedure: "/acme.Things/Get", Rule: kernel.Rule{Rates: []kernel.Rate{{Calls: 1, Window: time.Minute, Per: kernel.PerAddress}}}}
	srv := serve(t, Options{Limiter: kernel.NewMemoryLimiter()}, r, echo)
	if code, body := do(t, srv, "GET", "/things", "", nil); code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	res, err := http.Get(srv.URL + "/things")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusTooManyRequests || res.Header.Get("Retry-After") != "60" {
		t.Errorf("%d with Retry-After %q, want 429 and 60", res.StatusCode, res.Header.Get("Retry-After"))
	}
	defer func() {
		if p, _ := recover().(string); !strings.Contains(p, "no Limiter") {
			t.Errorf("panic = %q", p)
		}
	}()
	serve(t, Options{}, r, echo)
}
