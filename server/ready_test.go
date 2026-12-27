package server

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/tradalab/scorix/kernel"
	scorixconnect "github.com/tradalab/scorix/transport/connect"
)

func run(t *testing.T, s *Server) (string, context.CancelFunc, chan error) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx, ln); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return "http://" + ln.Addr().String(), cancel, done
}

func get(t *testing.T, url string) (int, string) {
	t.Helper()
	res, err := http.Get(url)
	if err != nil {
		t.Error(err)
		return 0, ""
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, strings.TrimSpace(string(b))
}

func TestReadyzFollowsItsChecksAndTellsTheReasonToTheLogOnly(t *testing.T) {
	log := &safeBuffer{}
	s := New(Options{Log: slog.New(slog.NewTextHandler(log, nil))})
	var down atomic.Bool
	down.Store(true)
	s.Ready("cache", func(context.Context) error { return nil })
	s.Ready("postgres", func(context.Context) error {
		if down.Load() {
			return errors.New("connection refused")
		}
		return nil
	})
	base, _, _ := run(t, s)
	for range 3 {
		if status, body := get(t, base+"/readyz"); status != http.StatusServiceUnavailable || body != "not ready" {
			t.Fatalf("with postgres down: %d %q", status, body)
		}
	}
	if status, _ := get(t, base+"/healthz"); status != http.StatusNoContent {
		t.Fatalf("healthz = %d with postgres down, so every pod would restart", status)
	}
	time.Sleep(readyFor)
	if status, _ := get(t, base+"/readyz"); status != http.StatusServiceUnavailable {
		t.Fatal("still down")
	}
	down.Store(false)
	time.Sleep(readyFor)
	if status, body := get(t, base+"/readyz"); status != http.StatusOK || body != "ready" {
		t.Fatalf("with postgres back: %d %q", status, body)
	}
	out := log.String()
	if strings.Count(out, "not ready") != 1 || !strings.Contains(out, "postgres: connection refused") || strings.Count(out, "ready again") != 1 {
		t.Fatalf("the log should name each change once:\n%s", out)
	}
}

func TestACheckThatHangsOrPanicsFailsTheProbeInsteadOfHoldingIt(t *testing.T) {
	s := New(Options{})
	var calls atomic.Int32
	free := make(chan struct{})
	defer close(free)
	s.Ready("deaf", func(context.Context) error { calls.Add(1); <-free; return nil })
	s.Ready("broken", func(context.Context) error { panic("nil pool") })
	base, _, _ := run(t, s)
	for range 2 {
		begun := time.Now()
		if status, _ := get(t, base+"/readyz"); status != http.StatusServiceUnavailable || time.Since(begun) > readyTimeout+time.Second {
			t.Fatalf("%d after %v", status, time.Since(begun))
		}
		time.Sleep(readyFor)
	}
	if calls.Load() != 1 {
		t.Fatalf("a check that never returns was started %d times", calls.Load())
	}
}

func TestAHundredProbesAtOnceAskEachCheckOnce(t *testing.T) {
	s := New(Options{})
	var calls atomic.Int32
	s.Ready("postgres", func(context.Context) error { calls.Add(1); time.Sleep(50 * time.Millisecond); return nil })
	base, _, _ := run(t, s)
	var wg sync.WaitGroup
	for range 100 {
		wg.Go(func() {
			if status, _ := get(t, base+"/readyz"); status != http.StatusOK {
				t.Errorf("readyz = %d", status)
			}
		})
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("the check ran %d times", calls.Load())
	}
}

func TestADrainingServerIsNotReadyYetStillAnswersCallsUntilItStops(t *testing.T) {
	m, err := scorixconnect.NewMux(scorixconnect.Options{Auth: anyone, Timeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	scorixconnect.Unary(m, echo, kernel.Rule{}, upper)
	s := New(Options{Drain: 700 * time.Millisecond})
	s.Mount("/test.Echo/", m)
	base, stop, done := run(t, s)
	if status, _ := get(t, base+"/readyz"); status != http.StatusOK {
		t.Fatalf("before the stop: %d", status)
	}
	begun := time.Now()
	stop()
	for status := 0; status != http.StatusServiceUnavailable; status, _ = get(t, base+"/readyz") {
		if time.Since(begun) > 300*time.Millisecond {
			t.Fatal("readyz stays 200 while the server drains")
		}
	}
	fresh := scorixconnect.Dial(base, scorixconnect.ConnOptions{})
	if res, err := scorixconnect.Call[wrapperspb.StringValue, wrapperspb.StringValue](t.Context(), fresh, echo, wrapperspb.String("x")); err != nil || res.GetValue() != "<x>" {
		t.Fatalf("a call during the drain: %v, %v", res, err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if took := time.Since(begun); took < 700*time.Millisecond || took > 3*time.Second {
		t.Fatalf("Run returned after %v", took)
	}
}

func TestReadyzIsNotShedAndAServiceMayServeItsOwn(t *testing.T) {
	hold, entered := make(chan struct{}), make(chan struct{})
	s := New(Options{MaxInFlight: 1})
	s.Mount("/hold", http.HandlerFunc(func(http.ResponseWriter, *http.Request) { close(entered); <-hold }))
	base, _, _ := run(t, s)
	go http.Get(base + "/hold")
	<-entered
	status, _ := get(t, base+"/readyz")
	close(hold)
	if status != http.StatusOK {
		t.Fatalf("readyz = %d at the cap", status)
	}
	for _, pattern := range []string{"/readyz", "GET /readyz"} {
		own := New(Options{})
		own.Probe(pattern, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }))
		base, _, _ := run(t, own)
		if status, _ := get(t, base+"/readyz"); status != http.StatusTeapot {
			t.Fatalf("%s: the service's own readyz lost, %d", pattern, status)
		}
	}
}

func TestAServerRunAgainIsReadyAgain(t *testing.T) {
	s := New(Options{})
	_, stop, done := run(t, s)
	stop()
	<-done
	base, _, _ := run(t, s)
	if status, _ := get(t, base+"/readyz"); status != http.StatusOK {
		t.Fatalf("readyz = %d on the second Run", status)
	}
}

func TestTheCPUIsStillMeasuredWhileDraining(t *testing.T) {
	s := New(Options{ShedAboveCPU: 0.9, Drain: 5 * sampleEvery})
	_, stop, done := run(t, s)
	time.Sleep(2 * sampleEvery)
	stop()
	time.Sleep(sampleEvery / 2)
	s.cpu.share.Store(0x3ff0000000000000)
	<-done
	if s.cpuOn.Load() && s.cpu.load() == 1 {
		t.Fatal("the CPU share froze at the stop, so a drain that begins hot would shed to its end")
	}
}

func TestADrainingServerSendsItsHTTP1ConnectionsElsewhere(t *testing.T) {
	s := New(Options{Drain: 500 * time.Millisecond})
	s.Mount("/x", http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	base, stop, _ := run(t, s)
	closing := func() bool {
		res, err := http.Get(base + "/x")
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.Close
	}
	if closing() {
		t.Fatal("a serving server closes its connections")
	}
	stop()
	for !s.ready.draining.Load() {
		time.Sleep(time.Millisecond)
	}
	if !closing() {
		t.Fatal("a client keeps its connection to a server about to stop, and loses the call it sends as it closes")
	}
}
