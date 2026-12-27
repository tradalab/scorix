package server

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	readyTimeout = 2 * time.Second
	readyFor     = time.Second
)

type readyCheck struct {
	name string
	run  func(context.Context) error
	busy atomic.Bool
}

type readiness struct {
	draining atomic.Bool
	mu       sync.Mutex
	checks   []*readyCheck
	at       time.Time
	failing  []string
}

// Ready adds a check that GET /readyz answers 503 for while it fails, panics or takes over 2s, such as
// db.PingContext. The checks run together, at most once a second however many probes ask.
// With none added /readyz is 200 until the server stops. Keep them out of a liveness probe.
func (s *Server) Ready(name string, check func(context.Context) error) {
	s.ready.mu.Lock()
	defer s.ready.mu.Unlock()
	s.ready.checks = append(s.ready.checks, &readyCheck{name: name, run: check})
	s.ready.at = time.Time{}
}

func (c *readyCheck) ask(ctx context.Context) error {
	if !c.busy.CompareAndSwap(false, true) {
		return fmt.Errorf("the last check is still running after %v", readyTimeout)
	}
	done := make(chan error, 1)
	go func() {
		var err error
		defer func() {
			if p := recover(); p != nil {
				err = fmt.Errorf("the check panicked: %v", p)
			}
			c.busy.Store(false)
			done <- err
		}()
		err = c.run(ctx)
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return fmt.Errorf("no answer within %v", readyTimeout)
	}
}

func (r *readiness) ok(log *slog.Logger) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.at.IsZero() && time.Since(r.at) < readyFor {
		return len(r.failing) == 0
	}
	ctx, cancel := context.WithTimeout(context.Background(), readyTimeout)
	defer cancel()
	errs := make([]error, len(r.checks))
	var wg sync.WaitGroup
	for i, c := range r.checks {
		wg.Go(func() { errs[i] = c.ask(ctx) })
	}
	wg.Wait()
	var failing, why []string
	for i, err := range errs {
		if err != nil {
			failing = append(failing, r.checks[i].name)
			why = append(why, r.checks[i].name+": "+err.Error())
		}
	}
	if log != nil && !slices.Equal(failing, r.failing) {
		if len(failing) == 0 {
			log.Info("server: ready again")
		} else {
			log.Warn("server: not ready", "checks", strings.Join(why, "; "))
		}
	}
	r.failing, r.at = failing, time.Now()
	return len(failing) == 0
}

func (s *Server) serveReady(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.ready.draining.Load() || !s.ready.ok(s.opt.Log) {
		http.Error(w, "not ready", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte("ready\n"))
}
