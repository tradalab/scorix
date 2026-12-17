package identity

import (
	"context"
	"time"
)

const (
	InvalidateStamp     = "stamp"
	InvalidateDecisions = "authz"
	InvalidateAll       = "*"
)

// Bus carries cache invalidations between replicas: InvalidateStamp with a user id,
// InvalidateDecisions, or InvalidateAll. Subscribers get their own replica's messages too and must
// not block; inside Atomic a message goes out only when the unit commits.
type Bus interface {
	Publish(ctx context.Context, kind, id string) error
	Subscribe(fn func(kind, id string)) (stop func())
}

// BusOpener is a store that can carry invalidations between the replicas sharing it; a nil
// Bus means one process holds the store and needs none. close stops it.
type BusOpener interface {
	OpenBus(ctx context.Context) (bus Bus, close func(), err error)
}

// JobClaimer is a store that lets the replicas sharing it run each background job once per
// period: ClaimJob is true for exactly one caller while job name last started at or before
// now minus every, and records now as its start.
type JobClaimer interface {
	ClaimJob(ctx context.Context, name string, now time.Time, every time.Duration) (bool, error)
}
