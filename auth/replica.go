package auth

import (
	"context"
	"time"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/logger"
)

func (a *appAuth) jobClaimer() identity.JobClaimer {
	return a.web().jobs
}

func jobWindow(every time.Duration) time.Duration { return every - every/10 }

func (a *appAuth) runOnOneReplica(ctx context.Context, job string, every time.Duration, run func()) {
	c := a.jobClaimer()
	if c == nil {
		run()
		return
	}
	ok, err := c.ClaimJob(ctx, job, time.Now(), jobWindow(every))
	switch {
	case err != nil:
		if ctx.Err() == nil {
			logger.Warn("scorix: a background job could not be claimed", "job", job, "error", err)
		}
		return
	case !ok:
		return
	}
	run()
}

func (a *appAuth) openBus(w *webAuth, o identity.BusOpener) {
	if o == nil || w.bus != nil {
		return
	}
	bus, stop, err := o.OpenBus(context.Background())
	if err != nil {
		logger.Warn("scorix web: no invalidation bus, so other replicas keep cached stamps and decisions up to their TTL", "error", err)
		return
	}
	if bus == nil {
		return
	}
	w.bus, w.closeBus = bus, stop
}
