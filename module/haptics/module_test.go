package haptics

import (
	"context"
	"testing"

	"github.com/tradalab/scorix/fault"
)

func TestAKnownStyleIsUnavailableOffAndroid(t *testing.T) {
	m, ctx := New(), context.Background()
	for name, err := range map[string]error{
		"impact":       m.Impact(ctx, Style{Style: "heavy"}),
		"impact empty": m.Impact(ctx, Style{}),
		"notification": m.Notification(ctx, Style{Style: "warning"}),
		"selection":    m.Selection(ctx),
	} {
		if fault.CodeOf(err) != fault.CodeUnavailable {
			t.Errorf("%s err = %v, want unavailable", name, err)
		}
	}
}

func TestAnUnknownStyleIsRefusedBeforeTheHost(t *testing.T) {
	m, ctx := New(), context.Background()
	for name, err := range map[string]error{
		"impact":       m.Impact(ctx, Style{Style: "success"}),
		"notification": m.Notification(ctx, Style{Style: "heavy"}),
	} {
		if fault.CodeOf(err) != "invalid_request" {
			t.Errorf("%s err = %v, want invalid_request", name, err)
		}
	}
}
