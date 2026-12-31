// Package server hosts a scorix service on the network: one listener that speaks HTTP/1.1
// and cleartext HTTP/2, so gRPC clients without TLS reach it as well as browsers do.
package server

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"

	"github.com/tradalab/scorix/internal/slowbody"
	"github.com/tradalab/scorix/observe"
	"github.com/tradalab/scorix/webreq"
	"github.com/tradalab/scorix/workload"
)

type Options struct {
	Addr string
	// Log gets one access line per request and rides in each request's context; nil logs
	// nothing. A line names the method, path, status, duration and size, never the query or body.
	Log *slog.Logger
	// Grace is how long Run waits for calls in flight once ctx ends; zero means 10s.
	Grace time.Duration
	// Drain is how long Run keeps taking calls once ctx ends, while /readyz already answers 503, so a load
	// balancer stops sending before the listener closes; Grace starts after it. Zero closes at once.
	Drain time.Duration
	// MaxInFlight caps the calls served at once across every Mount; the next one gets 503, which
	// Connect and gRPC clients read as unavailable. A background rpc is refused once three quarters
	// are taken. Zero means no cap; healthz and readyz are never shed.
	MaxInFlight int
	// TLS serves HTTP/1.1 and HTTP/2 over TLS with these certificates instead of cleartext
	// HTTP/2; nil serves cleartext, for a mesh or ingress that terminates TLS in front.
	TLS *tls.Config
	// OnShed hears of each call MaxInFlight or ShedAboveCPU turned away, for a metric; nil hears nothing.
	OnShed func(r *http.Request)
	// ShedAboveCPU, a share such as 0.9, sheds with 503 while CPU use of the cgroup quota or GOMAXPROCS is
	// above it and more calls are in flight than recently finished. gRPC calls and Connect streams are judged
	// but never counted. Zero never sheds, above 1 fails Run, and an unreadable CPU sheds nothing.
	ShedAboveCPU float64
	// BodyStall is how long a Mount may wait for the next bytes of a request body before the call ends with 408;
	// an upload that keeps moving is never cut, nor is a client or bidi stream. Zero means 30s, below zero no limit.
	BodyStall time.Duration
	// IdleTimeout closes a keep-alive connection nobody has used for that long; zero means 120s, below zero never.
	IdleTimeout time.Duration
	// Trust names the proxies whose X-Forwarded-* headers are believed, for the client address a
	// PerAddress rate counts. The zero value believes a loopback peer only, so behind an ingress set it.
	Trust webreq.Trust
}

type Server struct {
	opt      Options
	mux      *http.ServeMux
	slots    chan struct{}
	load     *shedder
	cpu      *sampler
	cpuOn    atomic.Bool
	root     fs.FS
	own      map[string]bool
	builtIns sync.Once
	ready    readiness
}

func New(opt Options) *Server {
	if opt.Grace == 0 {
		opt.Grace = 10 * time.Second
	}
	if opt.BodyStall == 0 {
		opt.BodyStall = 30 * time.Second
	}
	if opt.IdleTimeout == 0 {
		opt.IdleTimeout = 120 * time.Second
	}
	s := &Server{opt: opt, mux: http.NewServeMux(), root: os.DirFS("/"), own: map[string]bool{}}
	if opt.MaxInFlight > 0 {
		s.slots = make(chan struct{}, opt.MaxInFlight)
	}
	if opt.ShedAboveCPU > 0 {
		s.cpu = &sampler{}
		s.load = &shedder{threshold: opt.ShedAboveCPU, cpu: s.cpu.load, now: time.Now}
	}
	return s
}

func (s *Server) handle(pattern string, h http.Handler) {
	s.mux.Handle(pattern, h)
	if f := strings.Fields(pattern); len(f) == 1 || f[0] == http.MethodGet {
		s.own[f[len(f)-1]] = true
	}
}

// Mount serves h for every path under prefix, for example "/shorten.Rpc/". Each outer wraps it
// outside shedding, the first outermost, so a CORS outer still answers a preflight and labels a shed 503.
// Calls that h's own Background(*http.Request) bool names, as the connect and rest Muxes have it, are shed first.
func (s *Server) Mount(prefix string, h http.Handler, outer ...func(http.Handler) http.Handler) {
	h = s.bounded(s.shed(h))
	for i := len(outer) - 1; i >= 0; i-- {
		h = outer[i](h)
	}
	s.handle(prefix, h)
}

func (s *Server) bounded(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r, done := slowbody.Guard(w, r, s.opt.BodyStall, streams(r))
		defer done()
		defer dropForm(r)
		h.ServeHTTP(w, r)
	})
}

func dropForm(r *http.Request) {
	if r.MultipartForm != nil {
		_ = r.MultipartForm.RemoveAll()
	}
}

// StreamOptions shapes a Stream mount.
type StreamOptions struct {
	// MaxConns caps the connections h holds open at once; the next one gets 503 with Retry-After. Zero means no cap.
	MaxConns int
}

// Stream serves a long-lived h, such as SSE or a long poll, at pattern outside MaxInFlight and CPU shedding,
// capped by opt.MaxConns instead; each outer wraps it outside the cap like Mount. The access line, msg
// "stream", is written when the connection closes and carries its duration.
func (s *Server) Stream(pattern string, h http.Handler, opt StreamOptions, outer ...func(http.Handler) http.Handler) {
	h = s.capConns(h, opt.MaxConns)
	for i := len(outer) - 1; i >= 0; i-- {
		h = outer[i](h)
	}
	s.handle(pattern, h)
}

// Shed holds h to MaxInFlight and CPU shedding as Mount does, for calls that reach it another way,
// such as through a transport/ws Tunnel.
func (s *Server) Shed(h http.Handler) http.Handler { return s.shed(h) }

type streamMark struct{}

func (s *Server) capConns(h http.Handler, max int) http.Handler {
	var conns chan struct{}
	if max > 0 {
		conns = make(chan struct{}, max)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if mark, ok := r.Context().Value(streamMark{}).(*bool); ok {
			*mark = true
		}
		if conns == nil {
			h.ServeHTTP(w, r)
			return
		}
		select {
		case conns <- struct{}{}:
			defer func() { <-conns }()
			h.ServeHTTP(w, r)
		default:
			s.refuse(w, r, "the server is at its stream connection cap")
		}
	})
}

// Probe serves h at pattern, such as "GET /api/v1/healthz", and never sheds it, so h must stay cheap.
// A pattern that serves GET /healthz or /readyz, here or through Mount or Stream, replaces the built-in one;
// a service's own /readyz answers for Ready and Drain itself.
func (s *Server) Probe(pattern string, h http.Handler) { s.handle(pattern, h) }

func (s *Server) refuse(w http.ResponseWriter, r *http.Request, why string) {
	if s.opt.OnShed != nil {
		s.opt.OnShed(r)
	}
	w.Header().Set("Retry-After", "1")
	http.Error(w, why, http.StatusServiceUnavailable)
}

func (s *Server) shed(h http.Handler) http.Handler {
	if s.slots == nil && s.load == nil {
		return h
	}
	marked, _ := h.(interface{ Background(*http.Request) bool })
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		background := marked != nil && marked.Background(r)
		if background && s.slots != nil && len(s.slots) >= max(cap(s.slots)*3/4, 1) {
			s.refuse(w, r, "the server keeps its last places for calls someone is waiting for")
			return
		}
		if s.load != nil && s.cpuOn.Load() {
			if background && s.load.hot(s.load.now()) {
				s.refuse(w, r, "the server is out of CPU")
				return
			}
			if streams(r) {
				if !s.load.admit(s.load.now()) {
					s.refuse(w, r, "the server is out of CPU")
					return
				}
			} else {
				done, ok := s.load.allow()
				if !ok {
					s.refuse(w, r, "the server is out of CPU")
					return
				}
				defer done()
			}
		}
		if s.slots == nil {
			h.ServeHTTP(w, r)
			return
		}
		select {
		case s.slots <- struct{}{}:
			defer func() { <-s.slots }()
			h.ServeHTTP(w, r)
		default:
			s.refuse(w, r, "the server is at its in-flight cap")
		}
	})
}

func streams(r *http.Request) bool {
	ct := r.Header.Get("Content-Type")
	return strings.HasPrefix(ct, "application/grpc") || strings.HasPrefix(ct, "application/connect+")
}

func (s *Server) watchCPU(ctx context.Context) error {
	if s.load == nil {
		return nil
	}
	if s.opt.ShedAboveCPU > 1 {
		return fmt.Errorf("server: ShedAboveCPU %v is not a share between 0 and 1", s.opt.ShedAboveCPU)
	}
	src, err := cpuOf(s.root, runtime.GOMAXPROCS(0))
	if err == nil {
		s.cpu.src = src
		err = s.cpu.sample(time.Now())
	}
	if err != nil {
		if s.opt.Log != nil {
			s.opt.Log.Warn("server: CPU use cannot be read, so ShedAboveCPU sheds nothing", "error", err.Error())
		}
		return nil
	}
	s.cpuOn.Store(true)
	go func() {
		tick := time.NewTicker(sampleEvery)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-tick.C:
				_ = s.cpu.sample(now)
			}
		}
	}()
	return nil
}

// Run serves on ln until ctx ends and Drain has passed, then stops taking calls and waits up to
// Grace for the ones in flight. It returns nil after a clean stop, or an error once Grace ran out and the
// calls still running, streams among them, had their contexts cancelled and connections closed.
func (s *Server) Run(ctx context.Context, ln net.Listener) error {
	s.ready.draining.Store(false)
	watch, unwatch := context.WithCancel(context.WithoutCancel(ctx))
	defer unwatch()
	if err := s.watchCPU(watch); err != nil {
		return err
	}
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	if s.opt.TLS != nil {
		protocols.SetHTTP2(true)
		ln = tls.NewListener(ln, withALPN(s.opt.TLS))
	} else {
		protocols.SetUnencryptedHTTP2(true)
	}
	srv := &http.Server{
		Handler:           s.handler(),
		Protocols:         &protocols,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       s.opt.IdleTimeout,
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
	}
	s.ready.draining.Store(true)
	if s.opt.Drain > 0 {
		if s.opt.Log != nil {
			s.opt.Log.Info("server: draining", "for", s.opt.Drain.String())
		}
		select {
		case err := <-done:
			return err
		case <-time.After(s.opt.Drain):
		}
	}
	stop, cancel := context.WithTimeout(context.Background(), s.opt.Grace)
	defer cancel()
	err := srv.Shutdown(stop)
	if err != nil {
		srv.Close()
		err = fmt.Errorf("server: calls still running after the %v grace were cut off: %w", s.opt.Grace, err)
	}
	if serveErr := <-done; !errors.Is(serveErr, http.ErrServerClosed) {
		return serveErr
	}
	return err
}

func withALPN(c *tls.Config) *tls.Config {
	c = c.Clone()
	if len(c.NextProtos) == 0 {
		c.NextProtos = []string{"h2", "http/1.1"}
	}
	return c
}

type recorder struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (r *recorder) WriteHeader(status int) {
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}

func (r *recorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Hijack is for a WebSocket upgrade, whose library does not look behind Unwrap.
func (r *recorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(r.ResponseWriter).Hijack()
	if err == nil {
		r.status = http.StatusSwitchingProtocols
	}
	return conn, rw, err
}

func (r *recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func (r *recorder) Write(b []byte) (int, error) {
	n, err := r.ResponseWriter.Write(b)
	r.bytes += n
	return n, err
}

func grpcCode(h http.Header) (string, bool) {
	n, err := strconv.Atoi(h.Get(http.TrailerPrefix + "Grpc-Status"))
	if err != nil {
		return "", false
	}
	if n == 0 {
		return "ok", true
	}
	return connect.Code(n).String(), true
}

func (s *Server) handler() http.Handler {
	s.builtIns.Do(func() {
		if !s.own["/readyz"] {
			s.mux.HandleFunc("GET /readyz", s.serveReady)
		}
		if !s.own["/healthz"] {
			s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNoContent)
			})
		}
	})
	seen := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.ready.draining.Load() && r.ProtoMajor == 1 && r.Header.Get("Upgrade") == "" {
			w.Header().Set("Connection", "close")
		}
		r = webreq.With(r, s.opt.Trust.View(r))
		defer dropForm(r)
		s.mux.ServeHTTP(w, r)
	})
	if s.opt.Log == nil {
		return workload.Capture(seen)
	}
	return workload.Capture(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &recorder{ResponseWriter: w}
		stream := new(bool)
		ctx := context.WithValue(observe.WithLogger(r.Context(), s.opt.Log), streamMark{}, stream)
		seen.ServeHTTP(rec, r.WithContext(ctx))
		if rec.status == 0 {
			rec.status = http.StatusOK
		}
		attrs := []slog.Attr{
			slog.String("method", r.Method), slog.String("path", r.URL.Path), slog.Int("status", rec.status),
			slog.Duration("duration", time.Since(start)), slog.Int("bytes", rec.bytes),
		}
		if code, ok := grpcCode(rec.Header()); ok {
			attrs = append(attrs, slog.String("code", code))
		}
		msg := "request"
		if *stream {
			msg = "stream"
		}
		s.opt.Log.LogAttrs(r.Context(), slog.LevelInfo, msg, attrs...)
	}))
}

// ListenAndRun listens on Options.Addr and calls Run.
func (s *Server) ListenAndRun(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.opt.Addr)
	if err != nil {
		return err
	}
	return s.Run(ctx, ln)
}
