package shortcut

import (
	"context"
	"testing"

	"github.com/tradalab/scorix/fault"
)

func TestEveryCallIsUnavailableOffAndroid(t *testing.T) {
	m, ctx := New(), context.Background()
	_, listErr := m.List(ctx)
	_, launchErr := m.Launch(ctx)
	for name, err := range map[string]error{
		"Set":    m.Set(ctx, List{Items: []Shortcut{{ID: "draw", Label: "Draw", Icon: "ic_draw", Route: "/draw"}}}),
		"List":   listErr,
		"Remove": m.Remove(ctx, IDs{IDs: []string{"draw"}}),
		"Launch": launchErr,
	} {
		if fault.CodeOf(err) != fault.CodeUnavailable {
			t.Errorf("%s err = %v, want unavailable", name, err)
		}
	}
}

func TestSetRefusesAShortcutWithoutIDLabelOrWithABadIcon(t *testing.T) {
	for name, s := range map[string]Shortcut{
		"no id":    {Label: "Draw"},
		"no label": {ID: "draw"},
		"icon":     {ID: "draw", Label: "Draw", Icon: "ic-draw.png"},
	} {
		if err := New().Set(context.Background(), List{Items: []Shortcut{s}}); fault.CodeOf(err) != "invalid_request" {
			t.Errorf("%s: err = %v, want invalid_request", name, err)
		}
	}
}
