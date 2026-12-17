// Package observe carries a service's structured logger through a call's context, so what
// a handler logs names the call it belongs to without the handler passing anything along, and
// hands named counters and gauges to whatever Metrics the app plugged in.
package observe

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"sync/atomic"
)

// NewLogger writes JSON lines to w at level: "debug", "info", "warn" or "error".
func NewLogger(w io.Writer, level string) (*slog.Logger, error) {
	var l slog.Level
	if err := l.UnmarshalText([]byte(level)); err != nil {
		return nil, fmt.Errorf("observe: log level %q: want debug, info, warn or error", level)
	}
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: l})), nil
}

type loggerKey struct{}

func WithLogger(ctx context.Context, l *slog.Logger) context.Context {
	return context.WithValue(ctx, loggerKey{}, l)
}

// Log is the logger ctx carries, or slog.Default when it carries none.
func Log(ctx context.Context) *slog.Logger {
	if l, ok := ctx.Value(loggerKey{}).(*slog.Logger); ok {
		return l
	}
	return slog.Default()
}

// With returns ctx whose logger adds args to every line.
func With(ctx context.Context, args ...any) context.Context {
	return WithLogger(ctx, Log(ctx).With(args...))
}

// Label is one dimension of a metric, such as decision=deny.
type Label struct{ Key, Value string }

// Metrics takes counters and gauges by name, so an app can feed Prometheus or OpenTelemetry;
// telemetry.Telemetry.Metrics is one. Calls come from any goroutine and must not block.
type Metrics interface {
	Add(ctx context.Context, name string, delta int64, labels ...Label)
	Set(ctx context.Context, name string, value int64, labels ...Label)
}

type metricsKey struct{}

type metricsBox struct{ m Metrics }

var defaultMetrics atomic.Pointer[metricsBox]

// SetMetrics makes m the Metrics of every context that carries none; nil drops every value.
func SetMetrics(m Metrics) {
	if m == nil {
		defaultMetrics.Store(nil)
		return
	}
	defaultMetrics.Store(&metricsBox{m})
}

// WithMetrics returns ctx whose values go to m instead of the one SetMetrics set.
func WithMetrics(ctx context.Context, m Metrics) context.Context {
	return context.WithValue(ctx, metricsKey{}, m)
}

func metricsOf(ctx context.Context) Metrics {
	if m, ok := ctx.Value(metricsKey{}).(Metrics); ok && m != nil {
		return m
	}
	if b := defaultMetrics.Load(); b != nil {
		return b.m
	}
	return nil
}

// Count adds one to the counter name.
func Count(ctx context.Context, name string, labels ...Label) { Add(ctx, name, 1, labels...) }

// Add adds delta to the counter name.
func Add(ctx context.Context, name string, delta int64, labels ...Label) {
	if m := metricsOf(ctx); m != nil {
		m.Add(ctx, name, delta, labels...)
	}
}

// Gauge sets the gauge name to value.
func Gauge(ctx context.Context, name string, value int64, labels ...Label) {
	if m := metricsOf(ctx); m != nil {
		m.Set(ctx, name, value, labels...)
	}
}
