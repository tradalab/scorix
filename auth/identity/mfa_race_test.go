package identity_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tradalab/scorix/auth/identity"
)

type slowFactors struct {
	identity.MFAStore
}

func (s slowFactors) Factor(ctx context.Context, userID, kind string) (identity.Factor, error) {
	time.Sleep(20 * time.Millisecond)
	return s.MFAStore.Factor(ctx, userID, kind)
}

func TestConcurrentTOTPGuessesCannotOutrunTheThrottle(t *testing.T) {
	c := &fakeClock{now: start}
	m, _ := newMFA(c)
	enroll(t, m, c)
	m.Store = slowFactors{m.Store}
	var (
		wg      sync.WaitGroup
		checked atomic.Int32
	)
	for range 50 {
		wg.Go(func() {
			fresh := &identity.MFA{Store: m.Store, Throttle: &identity.Throttler{Creds: m.Throttle.Creds, Now: c.Now}, Now: c.Now}
			var throttled *identity.ThrottledError
			switch err := fresh.CheckTOTP(context.Background(), "ana", "000000"); {
			case errors.Is(err, identity.ErrMFAFailed):
				checked.Add(1)
			case errors.As(err, &throttled):
			default:
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if n := checked.Load(); n > 5 {
		t.Fatalf("%d of 50 concurrent guesses were checked, want at most the 5 free ones", n)
	}
}
