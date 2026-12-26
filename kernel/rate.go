package kernel

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/tradalab/scorix/fault"
)

// RatePer is who shares one count of a Rate.
type RatePer string

const (
	// PerCaller counts each principal, with who it acts for; an anonymous one counts as PerAddress.
	PerCaller RatePer = "caller"
	// PerTenant counts each tenant WithTenant named; a call that names none counts as PerCaller.
	PerTenant RatePer = "tenant"
	// PerAddress counts each network address, before the call is authenticated.
	PerAddress RatePer = "address"
	// PerAll counts every call together.
	PerAll RatePer = "all"
)

// Rate lets Calls through at once and then Calls every Window, evenly spread.
type Rate struct {
	Calls  int
	Window time.Duration
	Per    RatePer
}

// Limiter counts calls under key against calls every window. A wait above zero refuses the call,
// uncounted, and says when one would pass. Share one Limiter between replicas to share the count.
type Limiter interface {
	Take(ctx context.Context, key string, calls int, window time.Duration) (wait time.Duration, err error)
}

type tenantKey struct{}

// WithTenant names the organisation the caller acts in; an Authenticator sets it.
func WithTenant(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, tenantKey{}, id)
}

// TenantFrom is empty when no Authenticator named a tenant.
func TenantFrom(ctx context.Context) string {
	id, _ := ctx.Value(tenantKey{}).(string)
	return id
}

type addressKey struct{}

// WithAddress names the network address a call came from, without a port; a transport sets it.
func WithAddress(ctx context.Context, ip string) context.Context {
	return context.WithValue(ctx, addressKey{}, ip)
}

// AddressFrom is empty when the transport does not say, as for a call from a window.
func AddressFrom(ctx context.Context) string {
	ip, _ := ctx.Value(addressKey{}).(string)
	return ip
}

// ThrottleAddress applies r's PerAddress rates; a transport calls it before authenticating.
// A refusal is fault.CodeOverloaded with detail retry_after in whole seconds.
func (r Rule) ThrottleAddress(ctx context.Context, lim Limiter, procedure string) error {
	ip := AddressFrom(ctx)
	if ip == "" {
		return nil
	}
	return r.throttle(ctx, lim, procedure, func(per RatePer) (string, bool) {
		return "address " + ip, per == PerAddress
	})
}

// ThrottleCaller applies every rate ThrottleAddress did not; a transport calls it once p is known.
func (r Rule) ThrottleCaller(ctx context.Context, lim Limiter, procedure string, p Principal) error {
	return r.throttle(ctx, lim, procedure, func(per RatePer) (string, bool) {
		return sharer(ctx, p, per), per != PerAddress || AddressFrom(ctx) == ""
	})
}

func sharer(ctx context.Context, p Principal, per RatePer) string {
	ip, tenant := AddressFrom(ctx), TenantFrom(ctx)
	switch {
	case per == PerAll:
		return "all"
	case per == PerTenant && tenant != "":
		return "tenant " + tenant
	case ip != "" && (per == PerAddress || p.Kind == Anonymous):
		return "address " + ip
	}
	return callerKey(ctx, p)
}

func callerKey(ctx context.Context, p Principal) string {
	var b strings.Builder
	for _, q := range append(ActFrom(ctx), p) {
		fmt.Fprintf(&b, "%s:%q ", q.Kind, q.ID)
	}
	return b.String()
}

func (r Rule) throttle(ctx context.Context, lim Limiter, procedure string, who func(RatePer) (key string, applies bool)) error {
	for _, rate := range r.Rates {
		key, applies := who(rate.Per)
		if !applies {
			continue
		}
		wait, err := lim.Take(ctx, fmt.Sprintf("%s %d/%s %s %s", procedure, rate.Calls, rate.Window, rate.Per, key), rate.Calls, rate.Window)
		if err != nil {
			return fault.Errorf(fault.CodeUnavailable, "calls cannot be counted right now: %v", err)
		}
		if wait > 0 {
			after := int64((wait + time.Second - 1) / time.Second)
			return fault.Errorf(fault.CodeOverloaded, "over %d calls every %s; try again in %ds", rate.Calls, rate.Window, after).With("retry_after", after)
		}
	}
	return nil
}

// RetryAfter is the wait in seconds a refusal by a Rate names.
func RetryAfter(err error) (seconds int64, ok bool) {
	fe, ok := errors.AsType[*fault.Error](err)
	if !ok {
		return 0, false
	}
	seconds, ok = fe.Details["retry_after"].(int64)
	return seconds, ok
}

type memoryLimiter struct {
	mu    sync.Mutex
	now   func() time.Time
	next  map[string]time.Time
	prune time.Time
}

// NewMemoryLimiter counts in this process: with n replicas a caller gets up to n times the rate.
func NewMemoryLimiter() Limiter {
	return &memoryLimiter{now: time.Now, next: map[string]time.Time{}}
}

func (m *memoryLimiter) Take(_ context.Context, key string, calls int, window time.Duration) (time.Duration, error) {
	if calls <= 0 || window <= 0 {
		return 0, fmt.Errorf("kernel: a rate of %d calls every %v is not positive", calls, window)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	if now.After(m.prune) {
		for k, next := range m.next {
			if !next.After(now) {
				delete(m.next, k)
			}
		}
		m.prune = now.Add(time.Minute)
	}
	next := m.next[key]
	if next.Before(now) {
		next = now
	}
	next = next.Add(max(window/time.Duration(calls), 1))
	if wait := next.Sub(now) - window; wait > 0 {
		return wait, nil
	}
	m.next[key] = next
	return 0, nil
}

type fallbackLimiter struct {
	shared Limiter
	local  Limiter
	failed func(error)
}

// FallbackLimiter counts in this process while shared fails, so losing its store loosens the limits
// instead of refusing every call. failed, when not nil, hears each error.
func FallbackLimiter(shared Limiter, failed func(error)) Limiter {
	return fallbackLimiter{shared: shared, local: NewMemoryLimiter(), failed: failed}
}

func (f fallbackLimiter) Take(ctx context.Context, key string, calls int, window time.Duration) (time.Duration, error) {
	wait, err := f.shared.Take(ctx, key, calls, window)
	if err == nil {
		return wait, nil
	}
	if f.failed != nil {
		f.failed(err)
	}
	return f.local.Take(ctx, key, calls, window)
}
