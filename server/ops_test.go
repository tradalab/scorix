package server

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os/exec"
	"runtime/pprof"
	"strings"
	"testing"
)

func ops(t *testing.T, o Ops, addr string) string {
	t.Helper()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- o.Run(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	return "http://127.0.0.1:" + port
}

var gauge = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("up 1")) })

func TestTheOpsPortServesOnlyWhatIsTurnedOn(t *testing.T) {
	for name, c := range map[string]struct {
		o    Ops
		want map[string]int
	}{
		"metrics": {Ops{Metrics: gauge}, map[string]int{"/metrics": 200, "/debug/pprof/": 404, "/debug/pprof/heap": 404}},
		"pprof":   {Ops{Pprof: true}, map[string]int{"/metrics": 404, "/debug/pprof/": 200, "/debug/pprof/heap": 200, "/debug/pprof/none": 404, "/debug/pprof/heap?seconds=5": 400, "/debug/pprof/profile?seconds=NaN": 400, "/debug/pprof/profile?seconds=9999": 400, "/debug/pprof/trace?seconds=-1": 400}},
	} {
		base := ops(t, c.o, "127.0.0.1:0")
		for path, want := range c.want {
			if status, body := get(t, base+path); status != want {
				t.Errorf("%s: %s = %d %.80q, want %d", name, path, status, body, want)
			}
		}
	}
}

func TestTheServicePortAndTheDefaultMuxHaveNoMetricsOrProfiles(t *testing.T) {
	base, _, _ := run(t, New(Options{}))
	for _, path := range []string{"/metrics", "/debug/pprof/", "/debug/pprof/heap"} {
		if status, _ := get(t, base+path); status != http.StatusNotFound {
			t.Errorf("the service port answers %s with %d", path, status)
		}
		r, _ := http.NewRequest(http.MethodGet, path, nil)
		if _, pattern := http.DefaultServeMux.Handler(r); pattern != "" {
			t.Errorf("importing server registers %s on http.DefaultServeMux", pattern)
		}
	}
}

func TestGoToolPprofReadsAProfileAndOneRecordingRunsAtATime(t *testing.T) {
	base := ops(t, Ops{Pprof: true}, "127.0.0.1:0")
	if err := pprof.StartCPUProfile(io.Discard); err != nil {
		t.Fatal(err)
	}
	status, _ := get(t, base+"/debug/pprof/profile?seconds=0.01")
	pprof.StopCPUProfile()
	if status != http.StatusConflict {
		t.Errorf("a second recording = %d, want 409", status)
	}
	for path, want := range map[string]string{"profile?seconds=0.1": "Type: cpu", "heap?gc=1": "Type: inuse_space"} {
		out, _ := exec.Command("go", "tool", "pprof", "-top", base+"/debug/pprof/"+path).CombinedOutput()
		if !strings.Contains(string(out), want) {
			t.Errorf("%s: %s", path, out)
		}
	}
}

func TestPprofBeyondLoopbackIsWarnedAbout(t *testing.T) {
	for addr, want := range map[string]bool{"127.0.0.1:0": false, "0.0.0.0:0": true} {
		log := &safeBuffer{}
		base := ops(t, Ops{Pprof: true, Log: slog.New(slog.NewTextHandler(log, nil))}, addr)
		get(t, base+"/debug/pprof/")
		if strings.Contains(log.String(), "user data") != want {
			t.Errorf("%s: warned = %v, log %s", addr, !want, log)
		}
	}
}

func TestAnOpsPortWithNothingToServeStaysClosedAndOneThatCannotOpenSaysSo(t *testing.T) {
	if err := (Ops{Addr: "not an address"}).ListenAndRun(t.Context()); err != nil {
		t.Fatalf("nothing to serve: %v", err)
	}
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	for _, addr := range []string{"", taken.Addr().String()} {
		log := &safeBuffer{}
		if err := (Ops{Addr: addr, Metrics: gauge, Log: slog.New(slog.NewTextHandler(log, nil))}).ListenAndRun(t.Context()); err == nil || !strings.Contains(log.String(), "ops port") {
			t.Errorf("%q: %v, log %s", addr, err, log)
		}
	}
}
