package identity

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/observe"
)

// ErrUserGone is the StampSource answer for a user that is disabled, expired or deleted. It wraps
// ErrNoSession, so Sessions refuses to start a session for that user and ends the ones it has.
var ErrUserGone = fmt.Errorf("identity: the account is disabled or deleted: %w", ErrNoSession)

// UserStamps is a StampSource over Users for user and service principals; others have stamp "".
// A stamp is reused for TTL (default 30s) per user, Forget drops one at once, on every replica
// that Listens on Bus. A user that is User.IdPStale for IdPMaxAge is ErrUserGone.
type UserStamps struct {
	Users     UserStore
	TTL       time.Duration
	Now       func() time.Time
	IdPMaxAge time.Duration
	Bus       Bus

	mu    sync.Mutex
	cache map[string]cachedStamp
}

type cachedStamp struct {
	stamp string
	gone  bool
	at    time.Time
}

const (
	defaultStampTTL   = 30 * time.Second
	stampCacheSweepAt = 4096
	publishTimeout    = 2 * time.Second
)

var _ StampSource = (*UserStamps)(nil)

func (s *UserStamps) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *UserStamps) ttl() time.Duration {
	if s.TTL > 0 {
		return s.TTL
	}
	return defaultStampTTL
}

// Stamp is p's current stamp, or ErrUserGone.
func (s *UserStamps) Stamp(ctx context.Context, p kernel.Principal) (string, error) {
	if p.Kind != kernel.User && p.Kind != kernel.Service {
		return "", nil
	}
	now := s.now()
	s.mu.Lock()
	c, ok := s.cache[p.ID]
	s.mu.Unlock()
	if !ok || now.Sub(c.at) >= s.ttl() {
		u, err := s.Users.Get(ctx, p.ID)
		switch {
		case errors.Is(err, ErrNoUser):
			c = cachedStamp{gone: true, at: now}
		case err != nil:
			return "", err
		default:
			c = cachedStamp{stamp: u.Stamp, gone: u.Disabled || u.Expired(now) || u.IdPStale(now, s.IdPMaxAge), at: now}
		}
		s.mu.Lock()
		if s.cache == nil {
			s.cache = map[string]cachedStamp{}
		}
		if len(s.cache) >= stampCacheSweepAt {
			for id, old := range s.cache {
				if now.Sub(old.at) >= s.ttl() {
					delete(s.cache, id)
				}
			}
		}
		s.cache[p.ID] = c
		s.mu.Unlock()
	}
	if c.gone {
		return "", ErrUserGone
	}
	return c.stamp, nil
}

// Forget drops the cached stamp of user id here and publishes it on Bus.
func (s *UserStamps) Forget(id string) {
	s.drop(id)
	if s.Bus == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), publishTimeout)
	defer cancel()
	if err := s.Bus.Publish(ctx, InvalidateStamp, id); err != nil {
		observe.Log(ctx).Warn("identity: other replicas were not told a stamp changed", "user", id, "err", err)
	}
}

func (s *UserStamps) drop(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id == "" {
		clear(s.cache)
		return
	}
	delete(s.cache, id)
}

// Listen drops cached stamps on the invalidations Bus carries until stop; without a Bus it does nothing.
func (s *UserStamps) Listen() (stop func()) {
	if s.Bus == nil {
		return func() {}
	}
	return s.Bus.Subscribe(func(kind, id string) {
		switch {
		case kind == InvalidateAll:
			s.drop("")
		case kind == InvalidateStamp && id != "":
			s.drop(id)
		}
	})
}
