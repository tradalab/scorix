package connect

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

type flaky struct {
	fails int
	code  connect.Code
	after string

	hits int
	keys []string
}

func (f *flaky) dial(t *testing.T, retry Retry, grpc bool) (*Conn, *[]time.Duration) {
	t.Helper()
	h := connect.NewUnaryHandler(echo, func(_ context.Context, r *connect.Request[wrapperspb.StringValue]) (*connect.Response[wrapperspb.StringValue], error) {
		f.hits++
		f.keys = append(f.keys, r.Header().Get("Idempotency-Key"))
		if f.hits <= f.fails {
			err := connect.NewError(f.code, errors.New("as told"))
			if f.after != "" {
				err.Meta().Set("Retry-After", f.after)
			}
			return nil, err
		}
		return connect.NewResponse(r.Msg), nil
	})
	srv := httptest.NewUnstartedServer(h)
	srv.Config.Protocols = new(http.Protocols)
	srv.Config.Protocols.SetHTTP1(true)
	srv.Config.Protocols.SetUnencryptedHTTP2(true)
	srv.Start()
	t.Cleanup(srv.Close)
	conn := Dial(srv.URL, ConnOptions{Retry: retry, GRPC: grpc})
	conn.roll = func() float64 { return 1 }
	var slept []time.Duration
	conn.sleep = func(_ context.Context, d time.Duration) bool { slept = append(slept, d); return true }
	return conn, &slept
}

func sayIn(ctx context.Context, c *Conn) error {
	_, err := Call[wrapperspb.StringValue, wrapperspb.StringValue](ctx, c, echo, wrapperspb.String("x"))
	return err
}

func TestOnlyACallTheContractSaysIsSafeIsSentAgain(t *testing.T) {
	three := Retry{Attempts: 3}
	for name, c := range map[string]struct {
		f     flaky
		retry Retry
		mark  func(context.Context) context.Context
		hits  int
		ok    bool
	}{
		"repeatable":                    {flaky{fails: 2, code: connect.CodeUnavailable}, three, MethodRepeatable, 3, true},
		"replayed":                      {flaky{fails: 2, code: connect.CodeUnavailable}, three, MethodReplays, 3, true},
		"a first attempt still running": {flaky{fails: 1, code: connect.CodeAborted}, three, MethodReplays, 2, true},
		"aborted with no key":           {flaky{fails: 1, code: connect.CodeAborted}, three, MethodRepeatable, 1, false},
		"unmarked":                      {flaky{fails: 1, code: connect.CodeUnavailable}, three, func(ctx context.Context) context.Context { return ctx }, 1, false},
		"retries off":                   {flaky{fails: 1, code: connect.CodeUnavailable}, Retry{}, MethodRepeatable, 1, false},
		"attempts spent":                {flaky{fails: 9, code: connect.CodeUnavailable}, three, MethodRepeatable, 3, false},
		"a business refusal":            {flaky{fails: 1, code: connect.CodeNotFound}, three, MethodRepeatable, 1, false},
		"too large a reply":             {flaky{fails: 1, code: connect.CodeResourceExhausted}, three, MethodRepeatable, 1, false},
		"over a rate":                   {flaky{fails: 1, code: connect.CodeResourceExhausted, after: "2"}, three, MethodRepeatable, 2, true},
		"over a rate for long":          {flaky{fails: 1, code: connect.CodeResourceExhausted, after: "60"}, three, MethodRepeatable, 1, false},
	} {
		for _, grpc := range []bool{false, true} {
			f := c.f
			conn, slept := f.dial(t, c.retry, grpc)
			err := sayIn(c.mark(t.Context()), conn)
			if (err == nil) != c.ok || f.hits != c.hits {
				t.Errorf("%s (grpc %v): %v after %d attempts, want success %v after %d", name, grpc, err, f.hits, c.ok, c.hits)
			}
			if name == "over a rate" && (len(*slept) != 1 || (*slept)[0] < 2*time.Second) {
				t.Errorf("%s waited %v, want at least the 2s it was told", name, *slept)
			}
		}
	}
}

func TestEveryAttemptOfAReplayedCallCarriesOneKey(t *testing.T) {
	f := flaky{fails: 1, code: connect.CodeUnavailable}
	conn, _ := f.dial(t, Retry{Attempts: 2}, false)
	if err := sayIn(MethodReplays(t.Context()), conn); err != nil {
		t.Fatal(err)
	}
	if f.keys[0] == "" || f.keys[0] != f.keys[1] {
		t.Errorf("keys = %q, want one key twice", f.keys)
	}
	f = flaky{fails: 1, code: connect.CodeUnavailable}
	conn, _ = f.dial(t, Retry{Attempts: 2}, false)
	conn.opt.Header = func(_ context.Context, h http.Header) { h.Set("Idempotency-Key", "mine") }
	if err := sayIn(MethodReplays(t.Context()), conn); err != nil || f.keys[0] != "mine" || f.keys[1] != "mine" {
		t.Errorf("%v with keys %q, want the caller's own", err, f.keys)
	}
}

func TestACalleeThatIsDownGetsNoMoreRetriesThanTheBudget(t *testing.T) {
	f := flaky{fails: 1 << 30, code: connect.CodeUnavailable}
	conn, _ := f.dial(t, Retry{Attempts: 3, Budget: 0.1}, false)
	conn.roll = func() float64 { return 1 }
	const calls = 200
	for range calls {
		_ = sayIn(MethodRepeatable(t.Context()), conn)
	}
	if extra := f.hits - calls; extra < retryBurst || extra > retryBurst+calls/10 {
		t.Errorf("%d calls became %d attempts, want at most %d more", calls, f.hits, retryBurst+calls/10)
	}
}

func TestARetryThatCannotFinishInTimeIsNotTried(t *testing.T) {
	f := flaky{fails: 1, code: connect.CodeUnavailable, after: "3"}
	conn, slept := f.dial(t, Retry{Attempts: 3}, false)
	ctx, cancel := context.WithTimeout(MethodRepeatable(t.Context()), 2*time.Second)
	defer cancel()
	if err := sayIn(ctx, conn); connect.CodeOf(err) != connect.CodeUnavailable || f.hits != 1 || len(*slept) != 0 {
		t.Errorf("%v after %d attempts and %v asleep, want the first failure at once", err, f.hits, *slept)
	}
}
