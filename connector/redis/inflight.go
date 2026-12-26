package redis

import (
	"context"
	"crypto/rand"
	"fmt"
	"time"
)

var hold = NewScript(`
local t = redis.call('TIME')
local now = t[1] * 1000 + math.floor(t[2] / 1000)
local lease = tonumber(ARGV[3])
redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', now)
if redis.call('ZCARD', KEYS[1]) >= tonumber(ARGV[2]) then
  return 0
end
redis.call('ZADD', KEYS[1], now + lease, ARGV[1])
redis.call('PEXPIRE', KEYS[1], lease)
return 1
`)

var renew = NewScript(`
local t = redis.call('TIME')
local now = t[1] * 1000 + math.floor(t[2] / 1000)
redis.call('ZADD', KEYS[1], now + tonumber(ARGV[2]), ARGV[1])
redis.call('PEXPIRE', KEYS[1], ARGV[2])
return 1
`)

const (
	holdLease   = 30 * time.Second
	releaseWait = 2 * time.Second
)

// InFlight is a kernel.InFlight that counts in Redis, so every replica shares one count; the places
// of a replica that died come back within 30s. Wrap it in kernel.FallbackInFlight to keep serving
// while Redis is down.
type InFlight struct {
	c      *Client
	prefix string
	lease  time.Duration
}

// NewInFlight keeps its keys under prefix, such as "shorten:inflight:".
func NewInFlight(c *Client, prefix string) *InFlight {
	return &InFlight{c: c, prefix: prefix, lease: holdLease}
}

func (g *InFlight) Acquire(ctx context.Context, key string, limit int) (release func(), ok bool, err error) {
	key, id := g.prefix+key, rand.Text()
	taken, err := hold.Run(ctx, g.c, []string{key}, id, limit, g.lease.Milliseconds()).Int()
	if err != nil {
		if ctx.Err() != nil {
			g.drop(ctx, key, id)
		}
		return nil, false, fmt.Errorf("redis: count a running call: %w", err)
	}
	if taken == 0 {
		return nil, false, nil
	}
	renewing, stop := context.WithCancel(context.WithoutCancel(ctx))
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		g.renew(renewing, key, id)
	}()
	return func() {
		stop()
		<-stopped
		g.drop(ctx, key, id)
	}, true, nil
}

func (g *InFlight) renew(ctx context.Context, key, id string) {
	tick := time.NewTicker(g.lease / 3)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			_ = renew.Run(ctx, g.c, []string{key}, id, g.lease.Milliseconds()).Err()
		}
	}
}

func (g *InFlight) drop(ctx context.Context, key, id string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseWait)
	defer cancel()
	_ = g.c.ZRem(ctx, key, id).Err()
}
