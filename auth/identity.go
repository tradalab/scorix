package auth

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/events"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/logger"
)

const sweepAuditEvery = 24 * time.Hour

func auditRetentionFrom(getenv func(string) string) (time.Duration, error) {
	v := getenv("SCORIX_AUDIT_RETENTION")
	if v == "" {
		return 0, nil
	}
	days, err := strconv.Atoi(v)
	if err != nil || days <= 0 {
		return 0, fmt.Errorf("scorix: SCORIX_AUDIT_RETENTION is %q; set a whole number of days above 0", v)
	}
	return time.Duration(days) * 24 * time.Hour, nil
}

func (c WebAuth) auditRetention() time.Duration {
	if c.AuditRetention > 0 {
		return c.AuditRetention
	}
	return identity.DefaultAuditRetention
}

const setSinkName = "scorix-set"

type setSink struct {
	once, retrying *events.SETSender
	outbox         atomic.Bool
}

func newSETSink(url string, signer events.SETSigner) *setSink {
	client := &http.Client{Timeout: 10 * time.Second}
	return &setSink{
		once:     &events.SETSender{URL: url, Signer: signer, Client: client, Attempts: 1},
		retrying: &events.SETSender{URL: url, Signer: signer, Client: client},
	}
}

func (s *setSink) send(ctx context.Context, e identity.Event) error {
	if s.outbox.Load() {
		return s.once.Send(ctx, e)
	}
	return s.retrying.Send(ctx, e)
}

func (a *appAuth) identityHooks(w *webAuth) (*identity.Hooks, error) {
	var out identity.Hooks
	if h := a.opts.Hooks; h != nil {
		out = *h
		if h.Events != nil {
			w.events = events.NewEventQueue(0, 1, h.Events)
		}
	}
	signer, err := w.cfg.setSigner()
	if err != nil {
		return nil, err
	}
	if signer != nil {
		w.set = newSETSink(w.cfg.SETURL, *signer)
		out.Durable = maps.Clone(out.Durable)
		if out.Durable == nil {
			out.Durable = map[string]func(context.Context, identity.Event) error{}
		}
		out.Durable[setSinkName] = w.set.send
	}
	if len(out.Durable) > 0 {
		w.durable = &events.Dispatcher{Sinks: out.Durable}
	}
	record := out.Record
	out.Record = func(ctx context.Context, e identity.Event) {
		if record != nil {
			record(ctx, e)
		}
		if w.durable != nil {
			w.durable.Events(ctx, e)
		}
	}
	out.Events = func(ctx context.Context, e identity.Event) {
		events.CountEvent(ctx, e)
		a.signInNotices(ctx, e)
		if w.auditLog != nil {
			w.auditLog.RecordEvent(ctx, e)
		}
		if w.events != nil {
			w.events.Send(ctx, e)
		}
	}
	return &out, nil
}

func (a *appAuth) emitEvent(ctx context.Context, typ string, p kernel.Principal, data map[string]any) {
	w := a.web()
	if w.hooks == nil {
		return
	}
	actor, _ := kernel.PrincipalFrom(ctx)
	user := ""
	if p.Kind == kernel.User || p.Kind == kernel.Service {
		user = p.ID
	}
	w.hooks.Emit(ctx, identity.Event{Type: typ, Actor: actor, User: user, At: time.Now(), Data: data})
}

func (a *appAuth) sweepAudit(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if log := a.web().auditLog; log != nil {
			a.runOnOneReplica(ctx, "audit-sweep", every, func() {
				if n, err := log.Sweep(ctx); err != nil && ctx.Err() == nil {
					logger.Warn("scorix: sweeping old audit records failed", "error", err)
				} else if n > 0 {
					logger.Info("scorix: swept old audit records", "count", n)
				}
			})
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (a *appAuth) sweepExpired(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		a.runOnOneReplica(ctx, "expiry-sweep", every, func() { a.sweepExpiredOnce(ctx, time.Now()) })
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (a *appAuth) sweepExpiredOnce(ctx context.Context, now time.Time) {
	w := a.web()
	if th, ok := w.dir.(identity.ThrottleSweeper); ok {
		if n, err := th.Sweep(ctx, now.Add(-identity.ThrottleRetention)); err != nil && ctx.Err() == nil {
			logger.Warn("scorix: sweeping idle sign-in throttles failed", "error", err)
		} else if n > 0 {
			logger.Info("scorix: swept idle sign-in throttles", "count", n)
		}
	}
	if w.expiring != nil {
		if n, err := w.expiring.SweepExpired(ctx, now); err != nil && ctx.Err() == nil {
			logger.Warn("scorix: sweeping expired grants failed", "error", err)
		} else if n > 0 {
			logger.Info("scorix: swept expired grants and role bindings", "count", n)
		}
	}
}
