package authz

import "context"

const (
	InvalidateDecisions = "authz"
	InvalidateAll       = "*"
)

// Bus carries cache invalidations between replicas; identity.Bus has the same methods, so one
// value serves both. Subscribers also get their own replica's messages.
type Bus interface {
	Publish(ctx context.Context, kind, id string) error
	Subscribe(fn func(kind, id string)) (stop func())
}
