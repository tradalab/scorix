package events

import (
	"github.com/tradalab/scorix/auth/identity"

	"context"
	"strings"

	"github.com/tradalab/scorix/observe"
)

// CountEvent reports e to observe.Metrics: a sign-in by result and method, or a revoked session
// by reason; other events count nothing.
func CountEvent(ctx context.Context, e identity.Event) {
	switch e.Type {
	case identity.EventSignInSucceeded, identity.EventSignInFailed, identity.EventSignInThrottled:
		observe.Count(ctx, identity.MetricSignIns, observe.Label{Key: "result", Value: strings.TrimPrefix(e.Type, "signin.")},
			observe.Label{Key: "method", Value: signInMethod(e)})
	case identity.EventSessionRevoked:
		reason, _ := e.Data["reason"].(string)
		observe.Count(ctx, identity.MetricSessionsRevoked, observe.Label{Key: "reason", Value: reason})
	}
}

func signInMethod(e identity.Event) string {
	if f, _ := e.Data["factor"].(string); f != "" {
		return f
	}
	if src, _ := e.Data["source"].(string); strings.HasPrefix(src, "oidc") {
		return "oidc"
	}
	switch amr := e.Data["amr"].(type) {
	case []string:
		if len(amr) > 0 {
			return strings.Join(amr, "+")
		}
	case []any:
		parts := make([]string, 0, len(amr))
		for _, v := range amr {
			if s, ok := v.(string); ok {
				parts = append(parts, s)
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "+")
		}
	}
	return "password"
}

func dropped(ctx context.Context, reason string) {
	observe.Count(ctx, identity.MetricEventsDropped, observe.Label{Key: "reason", Value: reason})
}

// OutboxBacklog is an Outbox that can say how many entries wait for delivery and how many it
// gave up on; Dispatcher.Run reports both as gauges after each pass.
type OutboxBacklog interface {
	Backlog(ctx context.Context) (waiting, dead int, err error)
}
