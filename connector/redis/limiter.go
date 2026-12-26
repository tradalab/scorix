package redis

import (
	"context"
	"fmt"
	"time"
)

var take = NewScript(`
local t = redis.call('TIME')
local now = t[1] * 1000000 + t[2]
local step, window = tonumber(ARGV[1]), tonumber(ARGV[2])
local next = math.max(tonumber(redis.call('GET', KEYS[1]) or 0), now) + step
local wait = next - now - window
if wait > 0 then
  return wait
end
redis.call('SET', KEYS[1], string.format('%.0f', next), 'PX', math.ceil((next - now) / 1000))
return 0
`)

// Limiter is a kernel.Limiter that counts in Redis by Redis's own clock, so every replica shares
// one count. Wrap it in kernel.FallbackLimiter to keep serving while Redis is down.
type Limiter struct {
	c      *Client
	prefix string
}

// NewLimiter keeps its keys under prefix, such as "shorten:rate:".
func NewLimiter(c *Client, prefix string) *Limiter { return &Limiter{c: c, prefix: prefix} }

func (l *Limiter) Take(ctx context.Context, key string, calls int, window time.Duration) (time.Duration, error) {
	if calls <= 0 || window < time.Millisecond {
		return 0, fmt.Errorf("redis: a rate of %d calls every %v cannot be counted", calls, window)
	}
	step := max(window.Microseconds()/int64(calls), 1)
	wait, err := take.Run(ctx, l.c, []string{l.prefix + key}, step, window.Microseconds()).Int64()
	if err != nil {
		return 0, fmt.Errorf("redis: count a call: %w", err)
	}
	return time.Duration(wait) * time.Microsecond, nil
}
