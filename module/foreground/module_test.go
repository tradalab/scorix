package foreground

import (
	"context"
	"testing"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/module/moduletest"
	"github.com/tradalab/scorix/native"
)

func TestEveryCallIsUnavailableWithoutAnAndroidHost(t *testing.T) {
	ctx := context.Background()
	m := New()
	for name, err := range map[string]error{
		"Start":      m.Start(ctx, StartRequest{Title: "Leeway", Text: "Watching AIS"}),
		"Update":     m.Update(ctx, "3 targets"),
		"Stop":       m.Stop(ctx),
		"Alert":      m.Alert(ctx, AlertRequest{ID: "cpa", Title: "Collision risk"}),
		"ClearAlert": m.ClearAlert(ctx, "cpa"),
	} {
		if fault.CodeOf(err) != fault.CodeUnavailable {
			t.Errorf("%s err = %v, want code unavailable", name, err)
		}
	}
	if on, err := m.Running(ctx); on || fault.CodeOf(err) != fault.CodeUnavailable {
		t.Errorf("Running = %v, %v, want false and code unavailable", on, err)
	}
}

func TestRequestsMissingWhatTheNotificationNeedsAreRefusedBeforeTheHost(t *testing.T) {
	ctx := context.Background()
	for name, err := range map[string]error{
		"Start without title or text": Start(ctx, StartRequest{}),
		"Alert without id":            Alert(ctx, AlertRequest{Title: "Collision risk"}),
		"Alert without title or text": Alert(ctx, AlertRequest{ID: "cpa"}),
		"ClearAlert without id":       ClearAlert(ctx, ""),
	} {
		if fault.CodeOf(err) != "invalid_request" {
			t.Errorf("%s: err = %v, want code invalid_request", name, err)
		}
	}
}

func TestThePageReachesEveryMethodAtTheDeviceUnderTheForegroundCapability(t *testing.T) {
	r := moduletest.Load(t, New(), map[string]any{"enabled": true})
	for _, method := range []string{"Start", "Update", "Stop", "Running", "Alert", "ClearAlert"} {
		if got := r.Needs(method); got != "foreground" {
			t.Errorf("%s needs %q, want foreground", method, got)
		}
	}
	if _, err := r.Call("Update", "3 targets"); fault.CodeOf(err) != fault.CodeUnavailable {
		t.Errorf("Update over IPC err = %v, want code unavailable", err)
	}
	if _, err := r.Call("Start", map[string]string{}); fault.CodeOf(err) != "invalid_request" {
		t.Errorf("Start over IPC with nothing err = %v, want code invalid_request", err)
	}
}

func TestAHostWithoutThePluginIsUnavailableAndEveryOtherCodeIsKept(t *testing.T) {
	for code, want := range map[string]string{"no_plugin": fault.CodeUnavailable, "background": "background", "not_running": "not_running"} {
		if got := fault.CodeOf(mapErr(&native.Error{Plugin: "foreground", Method: "start", Code: code})); got != want {
			t.Errorf("host code %s became %q, want %q", code, got, want)
		}
	}
}
