package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"runtime"
	"runtime/pprof"
	"runtime/trace"
	"strconv"
	"time"
)

const longestProfile = 5 * time.Minute

// Ops is a second port for whoever runs the service, apart from Server so that no ingress rule for the
// service can expose it. It has no authentication: keep it inside the cluster or on a loopback address.
type Ops struct {
	Addr string
	// Metrics answers GET /metrics, such as telemetry's MetricsHandler; nil answers 404.
	Metrics http.Handler
	// Pprof answers GET /debug/pprof/ for go tool pprof. A heap profile or trace may hold user data, so
	// Run warns when the port is not on a loopback address.
	Pprof bool
	// Log hears that warning and why the port could not open; nil logs nothing.
	Log *slog.Logger
}

// Run serves on ln until ctx ends. Give it a context that outlives the Server's, so the port still
// answers while the service drains.
func (o Ops) Run(ctx context.Context, ln net.Listener) error {
	if tcp, ok := ln.Addr().(*net.TCPAddr); o.Pprof && o.Log != nil && ok && !tcp.IP.IsLoopback() {
		o.Log.Warn("server: pprof is open to every host that reaches this port, and a heap profile may hold user data", "addr", ln.Addr().String())
	}
	mux := http.NewServeMux()
	if o.Metrics != nil {
		mux.Handle("GET /metrics", o.Metrics)
	}
	if o.Pprof {
		mux.HandleFunc("GET /debug/pprof/{$}", listProfiles)
		mux.HandleFunc("GET /debug/pprof/{name}", serveProfile)
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 120 * time.Second}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
	}
	srv.Close()
	if err := <-done; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// ListenAndRun listens on Addr and calls Run. With neither Metrics nor Pprof it opens no port and returns nil.
func (o Ops) ListenAndRun(ctx context.Context) error {
	if o.Metrics == nil && !o.Pprof {
		return nil
	}
	if o.Addr == "" {
		return o.failed(errors.New("server: Ops.Addr is required"))
	}
	ln, err := net.Listen("tcp", o.Addr)
	if err != nil {
		return o.failed(fmt.Errorf("server: the ops port: %w", err))
	}
	return o.failed(o.Run(ctx, ln))
}

func (o Ops) failed(err error) error {
	if err != nil && o.Log != nil {
		o.Log.Error("server: the ops port is closed", "error", err.Error())
	}
	return err
}

func listProfiles(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	for _, p := range pprof.Profiles() {
		fmt.Fprintf(w, "%s %d\n", p.Name(), p.Count())
	}
	fmt.Fprint(w, "profile ?seconds=30\ntrace ?seconds=1\n")
}

func serveProfile(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	switch name {
	case "profile":
		record(w, r, name, 30*time.Second, func() error { return pprof.StartCPUProfile(w) }, pprof.StopCPUProfile)
		return
	case "trace":
		record(w, r, name, time.Second, func() error { return trace.Start(w) }, trace.Stop)
		return
	}
	p := pprof.Lookup(name)
	if p == nil {
		http.Error(w, "unknown profile", http.StatusNotFound)
		return
	}
	if r.FormValue("seconds") != "" {
		http.Error(w, "a profile over seconds is only built for profile and trace; take two and compare them with go tool pprof -base", http.StatusBadRequest)
		return
	}
	debug, _ := strconv.Atoi(r.FormValue("debug"))
	if name == "heap" && r.FormValue("gc") != "" {
		runtime.GC()
	}
	if debug > 0 {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	} else {
		attach(w, name)
	}
	_ = p.WriteTo(w, debug)
}

func attach(w http.ResponseWriter, name string) {
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
}

func record(w http.ResponseWriter, r *http.Request, name string, usual time.Duration, start func() error, stop func()) {
	long := usual
	if s := r.FormValue("seconds"); s != "" {
		n, err := strconv.ParseFloat(s, 64)
		if err != nil || !(n > 0 && n <= longestProfile.Seconds()) {
			http.Error(w, fmt.Sprintf("seconds must be above 0 and at most %v", longestProfile.Seconds()), http.StatusBadRequest)
			return
		}
		long = time.Duration(n * float64(time.Second))
	}
	attach(w, name)
	if err := start(); err != nil {
		w.Header().Del("Content-Disposition")
		http.Error(w, "a recording is already running", http.StatusConflict)
		return
	}
	defer stop()
	select {
	case <-time.After(long):
	case <-r.Context().Done():
	}
}
