package auth

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"time"

	"github.com/tradalab/scorix/app"
	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/auditlog"
	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/logger"
)

const (
	defaultExpiryNotice = 7 * day
	warnExpiryEvery     = 24 * time.Hour
)

var errNoNotices = fault.New(fault.CodeUnavailable, "this app keeps no notices; set SCORIX_WEB_LOCAL=1 with the sqlx module")

func (a *appAuth) notices() identity.NoticeStore {
	if a.w == nil {
		return nil
	}
	return a.web().stores.Notices
}

func (a *appAuth) addNotice(ctx context.Context, userID, kind, dedup string, data map[string]string) {
	st := a.notices()
	if st == nil || userID == "" {
		return
	}
	n := identity.Notice{ID: identity.NewID(), UserID: userID, Kind: kind, Data: data, Dedup: dedup, Created: time.Now()}
	if _, err := st.AddNotice(ctx, n); err != nil {
		logger.Warn("scorix: a security notice was not stored", "kind", kind, "error", err)
	}
}

// NoticeEvent is the event a signed-in user's frontends hear when a notice of theirs is stored on
// this replica; its payload is {"id", "kind"}. A frontend on another replica hears nothing.
const NoticeEvent = "sys:auth:notice"

type pushedNotices struct {
	identity.NoticeStore
	push func(identity.Notice)
}

func (p pushedNotices) AddNotice(ctx context.Context, n identity.Notice) (bool, error) {
	added, err := p.NoticeStore.AddNotice(ctx, n)
	if added && err == nil {
		p.push(n)
	}
	return added, err
}

func (a *appAuth) pushNotice(n identity.Notice) {
	data := map[string]string{"id": n.ID, "kind": n.Kind}
	for _, kind := range []kernel.Kind{kernel.User, kernel.Service} {
		a.EmitToPrincipal(kernel.Principal{Kind: kind, ID: n.UserID}, NoticeEvent, data)
	}
}

func (a *appAuth) signInNotices(ctx context.Context, e identity.Event) {
	if e.Type != identity.EventSignInSucceeded || e.User == "" || a.notices() == nil {
		return
	}
	w := a.web()
	if w.auditLog != nil {
		ip, _ := e.Data["ip"].(string)
		a.newPlaceNotices(ctx, w.auditLog, e.User, ip)
	}
	a.mfaNudge(ctx, e)
}

func (a *appAuth) newPlaceNotices(ctx context.Context, log *auditlog.AuditLog, userID, ip string) {
	list := func(decision, ip string, since time.Time, limit int) ([]identity.AuditRecord, bool) {
		page, _, err := log.Store.List(ctx, identity.AuditQuery{ActorKind: string(kernel.User), ActorID: userID, Procedure: auditlog.AuditSignIn,
			Decision: decision, ClientIP: ip, Since: since, Limit: limit})
		if err != nil {
			logger.Warn("scorix: the sign-in history for notices could not be read", "error", err)
		}
		return page, err == nil
	}
	last, ok := list(identity.DecisionAllow, "", time.Time{}, 1)
	if !ok {
		return
	}
	var since time.Time
	if len(last) > 0 {
		since = last[0].At
	} else if dir := a.web().dir; dir != nil {
		if u, err := dir.Get(ctx, userID); err == nil {
			since = u.Created
		}
	}
	if failed, ok := list(identity.DecisionDeny, "", since, identity.MaxListLimit); ok && len(failed) > 0 {
		a.addNotice(ctx, userID, identity.NoticeFailures, "", map[string]string{"count": strconv.Itoa(len(failed))})
	}
	if len(last) == 0 || ip == "" {
		return
	}
	if here, ok := list(identity.DecisionAllow, ip, time.Time{}, 1); ok && len(here) == 0 {
		a.addNotice(ctx, userID, identity.NoticeNewIP, "", map[string]string{"ip": ip})
	}
}

var strongMethods = []string{"otp", "hwk", "swk", "mfa"}

func (a *appAuth) mfaNudge(ctx context.Context, e identity.Event) {
	var amr []string
	switch v := e.Data["amr"].(type) {
	case []string:
		amr = v
	case []any:
		for _, m := range v {
			if s, ok := m.(string); ok {
				amr = append(amr, s)
			}
		}
	}
	if slices.ContainsFunc(amr, func(m string) bool { return slices.Contains(strongMethods, m) }) {
		return
	}
	w := a.web()
	if w.login == nil || w.dir == nil {
		return
	}
	acc := w.login.Accounts()
	u, err := w.dir.Get(ctx, e.User)
	if err != nil {
		return
	}
	held, err := acc.Holds(ctx, u, a.firstAdminRole())
	if err != nil || !held {
		return
	}
	if acc.SecondFactor != nil {
		if has, err := acc.SecondFactor(ctx, u.ID); err != nil || has {
			return
		}
	}
	a.addNotice(ctx, u.ID, identity.NoticeMFASuggested, identity.NoticeMFASuggested, nil)
}

func (a *appAuth) warnExpiry(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		a.runOnOneReplica(ctx, "expiry-notice", every, func() {
			if err := a.warnExpiryOnce(ctx, time.Now()); err != nil && ctx.Err() == nil {
				logger.Warn("scorix: raising expiry notices failed", "error", err)
			}
		})
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (a *appAuth) expiryNotice() time.Duration {
	switch d := a.web().cfg.ExpiryNotice; {
	case d < 0:
		return 0
	case d == 0:
		return defaultExpiryNotice
	default:
		return d
	}
}

func (a *appAuth) warnExpiryOnce(ctx context.Context, now time.Time) error {
	w, ahead := a.web(), a.expiryNotice()
	st := a.notices()
	if st == nil || w.dir == nil {
		return nil
	}
	if _, err := st.SweepNotices(ctx, now.Add(-identity.NoticeRetention)); err != nil {
		return err
	}
	if ahead == 0 {
		return nil
	}
	soon := func(at time.Time) bool { return !at.IsZero() && at.After(now) && !at.After(now.Add(ahead)) }
	warn := func(userID, what, id string, at time.Time) {
		a.addNotice(ctx, userID, identity.NoticeExpiry, "expiry:"+what+":"+id+":"+at.UTC().Format(time.RFC3339),
			map[string]string{"what": what, "id": id, "at": at.UTC().Format(time.RFC3339)})
	}
	q := identity.UserQuery{Limit: identity.MaxListLimit}
	for {
		page, next, err := w.dir.List(ctx, q)
		if err != nil {
			return err
		}
		for _, u := range page {
			if u.Disabled {
				continue
			}
			if u.ExpiresAt != nil && soon(*u.ExpiresAt) {
				warn(u.ID, "account", u.ID, *u.ExpiresAt)
			}
			if err := a.warnCredentials(ctx, u, soon, warn); err != nil {
				return err
			}
		}
		if next == "" {
			return nil
		}
		q.Cursor = next
	}
}

func (a *appAuth) warnCredentials(ctx context.Context, u identity.User, soon func(time.Time) bool, warn func(userID, what, id string, at time.Time)) error {
	st := a.web().stores
	if st.Tokens != nil {
		ts, err := st.Tokens.Tokens(ctx, u.ID)
		if err != nil {
			return err
		}
		for _, t := range ts {
			if soon(t.Expires) {
				warn(u.ID, "token", tokenReply(t).GetId(), t.Expires)
			}
		}
	}
	if st.Bindings != nil {
		bs, err := st.Bindings.Bindings(ctx, identity.SubjectUser, u.ID)
		if err != nil {
			return err
		}
		for _, b := range bs {
			if soon(b.Expires) {
				warn(u.ID, "binding", b.Role, b.Expires)
			}
		}
	}
	return nil
}

type noticeReply struct {
	ID      string            `json:"id"`
	Kind    string            `json:"kind"`
	Data    map[string]string `json:"data,omitempty"`
	Created time.Time         `json:"created"`
	Read    *time.Time        `json:"read"`
}

func (a *appAuth) registerNoticeCommands() {
	owner := func(ctx context.Context) (string, error) {
		p, ok := kernel.PrincipalFrom(ctx)
		if !ok || p.Kind != kernel.User && p.Kind != kernel.Service {
			return "", fault.New(fault.CodeInvalid, "only a signed-in user has notices")
		}
		return p.ID, nil
	}
	a.Command("sys:auth:notices:list", func(ctx context.Context, data json.RawMessage, _ app.ChunkStream) (any, error) {
		user, err := owner(ctx)
		if err != nil {
			return nil, err
		}
		st := a.notices()
		if st == nil {
			return nil, errNoNotices
		}
		var req struct {
			Cursor string `json:"cursor"`
			Limit  int    `json:"limit"`
			Unread bool   `json:"unread"`
		}
		if len(data) > 0 && string(data) != "null" {
			if err := json.Unmarshal(data, &req); err != nil {
				return nil, fault.New(fault.CodeInvalid, `sys:auth:notices:list takes {"cursor", "limit", "unread"}`)
			}
		}
		page, next, err := st.Notices(ctx, identity.NoticeQuery{UserID: user, Unread: req.Unread, Cursor: req.Cursor, Limit: req.Limit})
		if errors.Is(err, identity.ErrBadCursor) {
			return nil, fault.New(fault.CodeInvalid, "the cursor is not one this list returned")
		}
		if err != nil {
			return nil, err
		}
		out := struct {
			Notices    []noticeReply `json:"notices"`
			NextCursor string        `json:"nextCursor"`
		}{Notices: []noticeReply{}, NextCursor: next}
		for _, n := range page {
			r := noticeReply{ID: n.ID, Kind: n.Kind, Data: n.Data, Created: n.Created}
			if !n.Read.IsZero() {
				r.Read = &n.Read
			}
			out.Notices = append(out.Notices, r)
		}
		return out, nil
	})
	a.Rule("sys:auth:notices:list", kernel.Rule{Effect: kernel.EffectReadonly})
	a.Command("sys:auth:notices:unread", func(ctx context.Context, _ json.RawMessage, _ app.ChunkStream) (any, error) {
		user, err := owner(ctx)
		if err != nil {
			return nil, err
		}
		st := a.notices()
		if st == nil {
			return nil, errNoNotices
		}
		n, err := st.UnreadNotices(ctx, user)
		if err != nil {
			return nil, err
		}
		return map[string]int{"count": n}, nil
	})
	a.Rule("sys:auth:notices:unread", kernel.Rule{Effect: kernel.EffectReadonly})
	a.Command("sys:auth:notices:read", func(ctx context.Context, data json.RawMessage, _ app.ChunkStream) (any, error) {
		user, err := owner(ctx)
		if err != nil {
			return nil, err
		}
		st := a.notices()
		if st == nil {
			return nil, errNoNotices
		}
		if info, _ := kernel.AuthInfoFrom(ctx); info.Session == "" {
			return nil, fault.New(fault.CodeInvalid, "sys:auth:notices:read needs a caller signed in with a web session")
		}
		var req struct {
			IDs []string `json:"ids"`
			All bool     `json:"all"`
		}
		if err := json.Unmarshal(data, &req); err != nil || len(req.IDs) == 0 == !req.All {
			return nil, fault.New(fault.CodeInvalid, `sys:auth:notices:read takes {"ids": [...]} or {"all": true}`)
		}
		n, err := st.ReadNotices(ctx, user, req.IDs, time.Now())
		if err != nil {
			return nil, err
		}
		return map[string]int{"read": n}, nil
	})
	a.Rule("sys:auth:notices:read", kernel.Rule{Effect: kernel.EffectIdempotent})
	a.declareTarget("sys:auth:notices:read")
	a.Command("sys:auth:sessions:endAll", func(ctx context.Context, data json.RawMessage, _ app.ChunkStream) (any, error) {
		p, ok := kernel.PrincipalFrom(ctx)
		if !ok || p.Kind != kernel.User {
			return nil, fault.New(fault.CodeInvalid, "only a signed-in user has web sessions")
		}
		var req struct {
			KeepCurrent bool `json:"keepCurrent"`
		}
		if len(data) > 0 && string(data) != "null" {
			if err := json.Unmarshal(data, &req); err != nil {
				return nil, fault.New(fault.CodeInvalid, `sys:auth:sessions:endAll takes {"keepCurrent": true|false}`)
			}
		}
		info, _ := kernel.AuthInfoFrom(ctx)
		if req.KeepCurrent && info.Session == "" {
			return nil, fault.New(fault.CodeInvalid, "keepCurrent needs a caller signed in with a web session")
		}
		n, err := a.endSessions(ctx, p, info.Session, req.KeepCurrent)
		if err != nil {
			return nil, err
		}
		return map[string]int{"ended": n}, nil
	})
	a.Rule("sys:auth:sessions:endAll", kernel.Rule{Effect: kernel.EffectIdempotent, Audit: true, MaxAge: a.lifetimes().SessionRevokeMaxAge})
	a.declareTarget("sys:auth:sessions:endAll")
}

func (a *appAuth) endSessions(ctx context.Context, p kernel.Principal, current string, keepCurrent bool) (int, error) {
	sessions := a.web().sessions
	live, err := sessions.Of(ctx, p)
	if err != nil {
		return 0, err
	}
	ended := 0
	for _, s := range live {
		h := s.Handle()
		if keepCurrent && h == current {
			continue
		}
		done, err := sessions.End(ctx, p, h)
		if err != nil {
			return ended, err
		}
		if done {
			ended++
			a.emitEvent(ctx, identity.EventSessionRevoked, p, map[string]any{"session": h, "reason": "logout_everywhere"})
		}
	}
	return ended, nil
}
