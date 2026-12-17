package identity

import (
	"context"
	"time"
)

// OutboxEntry is one event waiting for one sink. DeliveryID stays the same across retries so a
// receiver can drop a repeat.
type OutboxEntry struct {
	ID         int64
	DeliveryID string
	Sink       string
	Event      Event
	Attempts   int
	NextAt     time.Time
	LastError  string
}

// Outbox keeps events until a sink takes them. Claim leases due entries to one caller until
// now+lease, so replicas sharing the store never hold the same entry at once. Retry with a zero
// next gives up: the entry stays with its last error and is never claimed again.
type Outbox interface {
	Add(ctx context.Context, sink string, e Event) error
	Claim(ctx context.Context, now time.Time, lease time.Duration, limit int) ([]OutboxEntry, error)
	Delivered(ctx context.Context, id int64) error
	Retry(ctx context.Context, id int64, next time.Time, lastErr string) error
}

// NewDeliveryID is a fresh OutboxEntry.DeliveryID for a store's Add.
func NewDeliveryID() string { return random(18) }
