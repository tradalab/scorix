package rest

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/tradalab/scorix/kernel"
)

func TestARouteOverItsCapAnswers429UntilACallEnds(t *testing.T) {
	entered, release := make(chan struct{}, 2), make(chan struct{})
	r := Route{Method: "GET", Path: "/things", Procedure: "/acme.Things/Get", Rule: kernel.Rule{Background: true, Caps: []kernel.Cap{{Calls: 1, Per: kernel.PerAll}}}}
	m, err := NewMux(Options{Auth: anyone, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	Handle(m, r, func(context.Context, *wrapperspb.StringValue) (*wrapperspb.StringValue, error) {
		entered <- struct{}{}
		<-release
		return wrapperspb.String("x"), nil
	})
	srv := httptest.NewServer(m)
	defer srv.Close()
	get := func() int {
		res, err := http.Get(srv.URL + "/things")
		if err != nil {
			return 0
		}
		_ = res.Body.Close()
		return res.StatusCode
	}
	first := make(chan int, 1)
	go func() { first <- get() }()
	<-entered
	if code := get(); code != http.StatusTooManyRequests {
		t.Errorf("a second call at once = %d, want 429", code)
	}
	close(release)
	if code := <-first; code != http.StatusOK {
		t.Errorf("the first = %d", code)
	}
	if code := get(); code != http.StatusOK {
		t.Errorf("after the first ended = %d", code)
	}
	if !m.Background(httptest.NewRequest("GET", "/things", nil)) || m.Background(httptest.NewRequest("GET", "/other", nil)) {
		t.Error("the mux names the wrong routes as background")
	}
}
