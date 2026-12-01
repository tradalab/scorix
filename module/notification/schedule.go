package notification

import (
	"context"
	"fmt"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/internal/hostapi"
)

type ScheduledNotify struct {
	// At is Unix milliseconds; a time already past is dropped.
	At      int64    `json:"at"`
	Title   string   `json:"title"`
	Text    string   `json:"text"`
	ID      string   `json:"id,omitempty"`
	Actions []Action `json:"actions,omitempty"`
}

type ScheduleRequest struct {
	Items []ScheduledNotify `json:"items"`
}

// Stored whole in the host's preferences and rewritten on every fire.
const maxScheduled = 500

// Schedule replaces every pending notification, so an app recomputes its list on each start
// rather than tracking what it set before; an empty list cancels them all. Android only.
// JS: scorix.invoke("mod:notification:Schedule", { items: [{ at: Date.now() + 3600e3, title: "...", text: "..." }] })
func (m *NotificationModule) Schedule(ctx context.Context, req ScheduleRequest) (string, error) {
	if len(req.Items) > maxScheduled {
		return "", fault.New("invalid_request", fmt.Sprintf("%d notifications, over the %d limit", len(req.Items), maxScheduled))
	}
	for _, it := range req.Items {
		if it.Title == "" && it.Text == "" {
			return "", fault.New("invalid_request", "a scheduled notification needs a title or a text")
		}
	}
	if err := schedule(ctx, req.Items, m.scheme); err != nil {
		return "", err
	}
	return "ok", nil
}

// Add schedules more notifications beside the pending ones, replacing any pending one of the same
// ID. Every item needs an ID, which Cancel takes. Android only.
// JS: scorix.invoke("mod:notification:Add", { items: [{ id: "rằm-8", at: Date.now() + 3600e3, title: "..." }] })
func (m *NotificationModule) Add(ctx context.Context, req ScheduleRequest) (string, error) {
	if len(req.Items) == 0 {
		return "", fault.New("invalid_request", "nothing to add: items is empty")
	}
	if len(req.Items) > maxScheduled {
		return "", fault.New("invalid_request", fmt.Sprintf("%d notifications, over the %d limit", len(req.Items), maxScheduled))
	}
	for _, it := range req.Items {
		if it.ID == "" {
			return "", fault.New("invalid_request", "an added notification needs an id, which Cancel takes")
		}
		if it.Title == "" && it.Text == "" {
			return "", fault.New("invalid_request", "a scheduled notification needs a title or a text")
		}
	}
	if pending, err := pendingScheduled(ctx); err == nil {
		if n := afterAdd(pending, req.Items); n > maxScheduled {
			return "", fault.New("invalid_request", fmt.Sprintf("%d notifications would be pending, over the %d limit", n, maxScheduled))
		}
	}
	if err := addScheduled(ctx, req.Items, m.scheme); err != nil {
		return "", err
	}
	return "ok", nil
}

func afterAdd(pending, items []ScheduledNotify) int {
	ids := make(map[string]bool, len(pending)+len(items))
	n := 0
	for _, it := range append(append([]ScheduledNotify{}, pending...), items...) {
		if it.ID == "" {
			n++
			continue
		}
		if !ids[it.ID] {
			ids[it.ID] = true
			n++
		}
	}
	return n
}

type CancelRequest struct {
	IDs []string `json:"ids"`
}

// Cancel drops the pending notifications of these IDs and takes down any of them already shown;
// an unknown ID is skipped. Android only.
// JS: scorix.invoke("mod:notification:Cancel", { ids: ["rằm-8"] })
func (m *NotificationModule) Cancel(ctx context.Context, req CancelRequest) (string, error) {
	if len(req.IDs) == 0 {
		return "", fault.New("invalid_request", "nothing to cancel: ids is empty")
	}
	if err := cancelScheduled(ctx, req.IDs); err != nil {
		return "", err
	}
	return "ok", nil
}

// Pending lists the notifications still to come, soonest first, as stored by the host, so it
// holds across a restart. Android only.
// JS: scorix.invoke("mod:notification:Pending")
func (m *NotificationModule) Pending(ctx context.Context) (*ScheduleRequest, error) {
	items, err := pendingScheduled(ctx)
	if err != nil {
		return nil, err
	}
	return &ScheduleRequest{Items: items}, nil
}

type Delivery struct {
	Enabled bool `json:"enabled"`
	// ExactAlarms is whether a scheduled notification fires on the minute; without it Android may
	// hold it some minutes. Always true before Android 12.
	ExactAlarms bool `json:"exactAlarms"`
	// Unrestricted is whether battery optimization is off for the app.
	Unrestricted bool `json:"unrestricted"`
}

// Delivery reports what decides whether a scheduled notification arrives on time, asking for
// nothing. Android only.
// JS: scorix.invoke("mod:notification:Delivery")
func (m *NotificationModule) Delivery(ctx context.Context) (*Delivery, error) {
	return delivery(ctx)
}

type SettingsRequest struct {
	// Page is notifications, exact_alarms or battery.
	Page string `json:"page"`
}

// OpenSettings opens the system settings page where the user changes what Delivery reports.
// exact_alarms needs SCHEDULE_EXACT_ALARM in the app's manifest. Android only.
// JS: scorix.invoke("mod:notification:OpenSettings", { page: "battery" })
func (m *NotificationModule) OpenSettings(ctx context.Context, req SettingsRequest) (string, error) {
	switch req.Page {
	case "notifications", "exact_alarms", "battery":
	default:
		return "", fault.New("invalid_request", fmt.Sprintf("page %q must be notifications, exact_alarms or battery", req.Page))
	}
	if err := openSettings(ctx, req.Page); err != nil {
		return "", err
	}
	return "ok", nil
}

func fromHost(n hostapi.ScheduledNotification) ScheduledNotify {
	s := ScheduledNotify{At: n.AtMs, Title: n.Content.Title, Text: n.Content.Text, ID: n.Content.Key}
	for _, b := range n.Content.Buttons {
		a := Action{Label: b.Label}
		if _, key, ok := parseActivation(b.Url); ok {
			a.Key = key
		}
		s.Actions = append(s.Actions, a)
	}
	return s
}
