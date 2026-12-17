package identity

import (
	"context"
	"time"

	"github.com/tradalab/scorix/kernel"
)

const (
	EventUserCreated       = "user.created"
	EventUserUpdated       = "user.updated"
	EventUserDisabled      = "user.disabled"
	EventUserEnabled       = "user.enabled"
	EventUserDeleted       = "user.deleted"
	EventTeamDeleted       = "team.deleted"
	EventCredentialChanged = "credential.changed"
	EventSignInSucceeded   = "signin.succeeded"
	EventSignInFailed      = "signin.failed"
	EventSignInThrottled   = "signin.throttled"
	EventAccessDenied      = "access.denied"
	EventSessionRevoked    = "session.revoked"
)

// Event is one thing that happened to an account: Actor did Type to User at At.
type Event struct {
	Type  string
	Actor kernel.Principal
	User  string
	At    time.Time
	Data  map[string]any
}

// Hooks let an app take part in identity changes. BeforeUserCreated may change or refuse a user
// before it is stored. Events gets each Event after its change is committed and must not block;
// wrap a slow sink in an events.EventQueue.
type Hooks struct {
	BeforeUserCreated func(ctx context.Context, u *User) error
	Events            func(ctx context.Context, e Event)
	// Record gets each Event first, inside the unit of work (Atomic) that made its change, so
	// a write it makes through a sqlstore commits or rolls back with that change.
	Record func(ctx context.Context, e Event)
	// Durable sinks get each event through an Outbox, at least once and retried, when the app
	// keeps one; without it they run off the call path like Events and a failure is logged.
	Durable map[string]func(ctx context.Context, e Event) error
}

// Emit hands e to h.Record at once and to h.Events once the unit of work ctx carries commits.
func (h *Hooks) Emit(ctx context.Context, e Event) {
	if h == nil {
		return
	}
	if h.Record != nil {
		h.Record(ctx, e)
	}
	if h.Events != nil {
		AfterCommit(ctx, func(ctx context.Context) { h.Events(ctx, e) })
	}
}
