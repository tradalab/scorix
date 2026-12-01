package notification

import (
	"context"
	"testing"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/internal/hostapi"
)

func TestScheduleValidation(t *testing.T) {
	m := New()
	for _, r := range []ScheduleRequest{
		{Items: make([]ScheduledNotify, maxScheduled+1)},
		{Items: []ScheduledNotify{{At: 1}}},
	} {
		if _, err := m.Schedule(context.Background(), r); fault.CodeOf(err) != "invalid_request" {
			t.Errorf("Schedule(%d items) err = %v, want invalid_request", len(r.Items), err)
		}
	}
	if _, err := m.Schedule(context.Background(), ScheduleRequest{Items: []ScheduledNotify{{At: 1, Title: "Rằm"}}}); fault.CodeOf(err) != fault.CodeUnavailable {
		t.Fatalf("Schedule err = %v, want code unavailable", err)
	}
}

func TestAddNeedsAnIDAndTextAndIsAndroidOnly(t *testing.T) {
	m := New()
	for name, r := range map[string]ScheduleRequest{
		"empty": {},
		"no id": {Items: []ScheduledNotify{{At: 1, Title: "Rằm"}}},
		"blank": {Items: []ScheduledNotify{{At: 1, ID: "r"}}},
		"over":  {Items: make([]ScheduledNotify, maxScheduled+1)},
	} {
		if _, err := m.Add(context.Background(), r); fault.CodeOf(err) != "invalid_request" {
			t.Errorf("%s: err = %v, want invalid_request", name, err)
		}
	}
	if _, err := m.Add(context.Background(), ScheduleRequest{Items: []ScheduledNotify{{At: 1, ID: "r", Title: "Rằm"}}}); fault.CodeOf(err) != fault.CodeUnavailable {
		t.Fatalf("Add err = %v, want code unavailable", err)
	}
}

func TestCancelNeedsIDsAndIsAndroidOnly(t *testing.T) {
	m := New()
	if _, err := m.Cancel(context.Background(), CancelRequest{}); fault.CodeOf(err) != "invalid_request" {
		t.Errorf("no ids: err = %v, want invalid_request", err)
	}
	if _, err := m.Cancel(context.Background(), CancelRequest{IDs: []string{"r"}}); fault.CodeOf(err) != fault.CodeUnavailable {
		t.Fatalf("Cancel err = %v, want code unavailable", err)
	}
}

func TestPendingAndDeliveryAreAndroidOnly(t *testing.T) {
	m := New()
	if _, err := m.Pending(context.Background()); fault.CodeOf(err) != fault.CodeUnavailable {
		t.Errorf("Pending err = %v, want code unavailable", err)
	}
	if _, err := m.Delivery(context.Background()); fault.CodeOf(err) != fault.CodeUnavailable {
		t.Errorf("Delivery err = %v, want code unavailable", err)
	}
}

func TestOpenSettingsTakesOnlyTheThreePages(t *testing.T) {
	m := New()
	if _, err := m.OpenSettings(context.Background(), SettingsRequest{Page: "wifi"}); fault.CodeOf(err) != "invalid_request" {
		t.Errorf("wifi: err = %v, want invalid_request", err)
	}
	for _, p := range []string{"notifications", "exact_alarms", "battery"} {
		if _, err := m.OpenSettings(context.Background(), SettingsRequest{Page: p}); fault.CodeOf(err) != fault.CodeUnavailable {
			t.Errorf("%s: err = %v, want code unavailable", p, err)
		}
	}
}

func TestPendingReadsBackTheIDAndButtonKeys(t *testing.T) {
	n := hostapi.ScheduledNotification{AtMs: 5, Content: hostapi.NotificationContent{
		Key: "r", Title: "Rằm", Text: "tháng 8",
		Buttons: []hostapi.NotificationButton{{Label: "Mở", Url: activationURL("lunar", "r", "open")}},
	}}
	got := fromHost(n)
	if got.ID != "r" || got.At != 5 || got.Title != "Rằm" || got.Text != "tháng 8" || len(got.Actions) != 1 || got.Actions[0] != (Action{Key: "open", Label: "Mở"}) {
		t.Fatalf("fromHost = %+v", got)
	}
}

func TestAddCountsPendingSoTheLimitHoldsAcrossCalls(t *testing.T) {
	pending := []ScheduledNotify{{ID: "a"}, {ID: "b"}, {}}
	if n := afterAdd(pending, []ScheduledNotify{{ID: "b"}, {ID: "c"}}); n != 4 {
		t.Fatalf("afterAdd = %d, want 4: a, b replaced, c and the unnamed one", n)
	}
}
