package connect

import (
	"context"
	"crypto/rand"
	"net/http"
	"strconv"
	"sync"
	"time"

	"connectrpc.com/connect"
)

// Retry sends a failed unary call again when the contract says that is safe: the rpc is READONLY or
// IDEMPOTENT, or it replays, and then every attempt carries one Idempotency-Key. Only unavailable
// and a refusal with Retry-After are retried, within the call's own deadline.
type Retry struct {
	// Attempts is how often one call may be sent in all; below 2 never retries.
	Attempts int
	// Budget is the share of calls that may be retries once a burst of 10 is spent, so a callee
	// that is down gets at most that much extra. Zero means 0.1.
	Budget float64
}

const (
	retryBurst    = 10
	backoffBase   = 50 * time.Millisecond
	backoffMax    = time.Second
	retryAfterMax = 5 * time.Second
)

type retrySafety int

const (
	safeToRepeat retrySafety = iota + 1
	safeByKey
)

type retryKey struct{}

// MethodRepeatable marks a call whose method leaves the same state when run twice. Generated
// clients call it for a READONLY or IDEMPOTENT rpc.
func MethodRepeatable(ctx context.Context) context.Context {
	return context.WithValue(ctx, retryKey{}, safeToRepeat)
}

// MethodReplays marks a call whose method answers a repeated Idempotency-Key with the first
// outcome. Generated clients call it for an rpc with the replay trait.
func MethodReplays(ctx context.Context) context.Context {
	return context.WithValue(ctx, retryKey{}, safeByKey)
}

type budget struct {
	mu     sync.Mutex
	share  float64
	tokens float64
}

func (b *budget) earn() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.tokens = min(b.tokens+b.share, retryBurst)
}

func (b *budget) spend() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (c *Conn) pause(err error, attempt int, safety retrySafety) (time.Duration, bool) {
	ce, ok := err.(*connect.Error)
	if !ok {
		return 0, false
	}
	after, named := retryAfter(ce.Meta())
	switch ce.Code() {
	case connect.CodeUnavailable:
	case connect.CodeResourceExhausted:
		if !named {
			return 0, false
		}
	case connect.CodeAborted:
		if safety != safeByKey {
			return 0, false
		}
	default:
		return 0, false
	}
	wait := time.Duration(c.roll() * float64(min(backoffBase<<attempt, backoffMax)))
	return after + wait, after <= retryAfterMax
}

func retryAfter(h http.Header) (time.Duration, bool) {
	n, err := strconv.Atoi(h.Get("Retry-After"))
	if err != nil || n < 0 {
		return 0, false
	}
	return time.Duration(n) * time.Second, true
}

func attempts[Res any](ctx context.Context, c *Conn, send func(key string) (*Res, bool, error)) (*Res, error) {
	safety, _ := ctx.Value(retryKey{}).(retrySafety)
	if c.opt.Retry.Attempts < 2 || safety == 0 {
		res, _, err := send("")
		return res, err
	}
	key := ""
	if safety == safeByKey {
		key = rand.Text()
	}
	c.budget.earn()
	res, sent, err := send(key)
	if !sent {
		return nil, err
	}
	for n := 1; err != nil && n < c.opt.Retry.Attempts; n++ {
		wait, again := c.pause(err, n-1, safety)
		if d, ok := ctx.Deadline(); !again || (ok && time.Until(d) <= wait) || !c.budget.spend() || !c.sleep(ctx, wait) {
			return nil, err
		}
		next, sent, nextErr := send(key)
		if !sent {
			return nil, err
		}
		res, err = next, nextErr
	}
	return res, err
}
