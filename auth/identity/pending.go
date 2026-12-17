package identity

import (
	"context"
	"errors"
	"time"
)

const (
	PendingPerIP = 20
	PendingLimit = 10000
)

var (
	ErrNoPending   = errors.New("identity: no such pending sign-in step, or it has expired")
	ErrPendingFull = errors.New("identity: too many sign-in steps of this kind are in flight")
)

// Pending is one unfinished sign-in step, such as an OIDC redirect or a passkey ceremony, kept
// under Kind and Key until Expires. Evict, when the kind is full, drops its oldest entry instead of
// refusing the Put; it is not stored.
type Pending struct {
	Kind     string
	Key      string
	IP       string
	Value    []byte
	Attempts int
	Expires  time.Time
	Evict    bool
}

// PendingStore keeps Pending steps where every replica sees them. Put first drops the kind's expired
// entries and, past PendingPerIP for p.IP, that IP's oldest; a kind at PendingLimit is ErrPendingFull
// unless p.Evict. Get and Take of a missing or expired entry are ErrNoPending; Take deletes at once.
type PendingStore interface {
	Put(ctx context.Context, p Pending) error
	Get(ctx context.Context, kind, key string, now time.Time) (Pending, error)
	Take(ctx context.Context, kind, key string, now time.Time) (Pending, error)
	Fail(ctx context.Context, kind, key string) (int, error)
	Delete(ctx context.Context, kind, key string) error
}
