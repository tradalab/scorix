package app

import (
	"time"

	"github.com/tradalab/scorix/authz"
)

// The lifetimes core uses where Options.Lifetimes leaves a field zero.
const (
	// DefaultStepUp is how long one local-bio confirmation lets its procedure run.
	DefaultStepUp = 5 * time.Minute
	// DefaultEventDecision is how long a socket reuses one decision on whether it may receive
	// an event, unless a grant change comes first.
	DefaultEventDecision = 30 * time.Second
	// DefaultAuthzCache is how long the Authorizer keeps a decision.
	DefaultAuthzCache = authz.DefaultCacheTTL
)

// Lifetimes is how long core trusts a past check. A zero field is its Default; a negative
// AuthzCache turns the Authorizer's cache off.
type Lifetimes struct {
	StepUp        time.Duration
	EventDecision time.Duration
	AuthzCache    time.Duration
}

func (a *App) lifetimes() Lifetimes {
	l := a.opts.Lifetimes
	if l.StepUp <= 0 {
		l.StepUp = DefaultStepUp
	}
	if l.EventDecision <= 0 {
		l.EventDecision = DefaultEventDecision
	}
	if l.AuthzCache == 0 {
		l.AuthzCache = DefaultAuthzCache
	}
	return l
}
