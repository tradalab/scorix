//go:build !android

package notification

import (
	"context"

	"github.com/tradalab/scorix/fault"
)

// A desktop app is not running at the hour, and its OS has no store to leave a notification in.
func schedule(context.Context, []ScheduledNotify, string) error {
	return fault.New(fault.CodeUnavailable, "scheduled notifications exist only on Android")
}

func addScheduled(context.Context, []ScheduledNotify, string) error {
	return fault.New(fault.CodeUnavailable, "scheduled notifications exist only on Android")
}

func cancelScheduled(context.Context, []string) error {
	return fault.New(fault.CodeUnavailable, "scheduled notifications exist only on Android")
}

func pendingScheduled(context.Context) ([]ScheduledNotify, error) {
	return nil, fault.New(fault.CodeUnavailable, "scheduled notifications exist only on Android")
}

func delivery(context.Context) (*Delivery, error) {
	return nil, fault.New(fault.CodeUnavailable, "delivery state exists only on Android")
}

func openSettings(context.Context, string) error {
	return fault.New(fault.CodeUnavailable, "these settings pages exist only on Android")
}
