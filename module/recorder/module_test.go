package recorder

import (
	"context"
	"testing"

	"github.com/tradalab/scorix/fault"
)

func TestEveryValidCallIsUnavailableOffAndroid(t *testing.T) {
	m, ctx := New(), context.Background()
	_, start := m.Start(ctx, StartRequest{MaxMs: 1000})
	_, stop := m.Stop(ctx)
	_, status := m.Status(ctx)
	for name, err := range map[string]error{"start": start, "stop": stop, "cancel": m.Cancel(ctx), "status": status} {
		if fault.CodeOf(err) != fault.CodeUnavailable {
			t.Errorf("%s err = %v, want unavailable", name, err)
		}
	}
}

func TestALimitOutsideTenMinutesIsRefusedBeforeTheHost(t *testing.T) {
	m, ctx := New(), context.Background()
	for _, ms := range []int{-1, maxMs + 1} {
		if _, err := m.Start(ctx, StartRequest{MaxMs: ms}); fault.CodeOf(err) != "invalid_request" {
			t.Errorf("max_ms %d err = %v, want invalid_request", ms, err)
		}
	}
}
