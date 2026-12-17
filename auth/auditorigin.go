package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/auditlog"
	"github.com/tradalab/scorix/auth/internal/web"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/pat"
	"github.com/tradalab/scorix/webreq"
	"google.golang.org/protobuf/proto"
)

func withOrigin(ctx context.Context, r *http.Request) context.Context {
	o := auditlog.Origin{ClientIP: webreq.Of(r).ClientIP, UserAgent: r.UserAgent()}
	if info, ok := kernel.AuthInfoFrom(ctx); ok && info.Session != "" {
		o.Credential = auditlog.SessionCredential(info.Session)
	} else if _, ok := pat.ScopesFrom(ctx); ok {
		if raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok && raw != "" {
			o.Credential = auditlog.TokenCredential(strings.TrimSpace(raw))
		}
	}
	return auditlog.WithOrigin(ctx, o)
}

const auditTargetTeam = "team"

type auditResolver func(ctx context.Context, body string) (web.Action, web.Target, bool)

func (a *appAuth) declareAuditTarget(name string, resolve auditResolver) {
	if a.auditTargets == nil {
		a.auditTargets = map[string]auditResolver{}
	}
	a.auditTargets[name] = resolve
}

func auditTargetFrom[Req proto.Message](newReq func() Req, target func(context.Context, Req) (web.Action, web.Target, error)) auditResolver {
	return func(ctx context.Context, body string) (web.Action, web.Target, bool) {
		req := newReq()
		if body != "" && decodeRequest(json.RawMessage(body), req) != nil {
			return "", web.Target{}, false
		}
		act, t, err := target(ctx, req)
		return act, t, err == nil
	}
}

func auditTargetOf(t web.Target) (kind, id string) {
	switch {
	case t.Kind == web.TargetBinding || t.Kind == web.TargetGrant:
		return string(t.Subject), t.ID
	case t.Kind == web.TargetTeam && t.Member != "":
		return identity.AuditTargetUser, t.Member
	}
	return string(t.Kind), t.ID
}

func (a *appAuth) auditTarget(ctx context.Context, rec kernel.Audit) (kind, id, login string) {
	if resolve, declared := a.auditTargets[rec.Procedure]; declared {
		if act, t, ok := resolve(kernel.WithPrincipal(ctx, rec.Principal), rec.RequestJSON()); ok {
			if act == web.ActCreateUser || act == web.ActInvite {
				login = t.ID
				if sent, ok := kernel.RequestFrom(ctx); ok {
					login, _ = sent.Field("login")
				}
				if act == web.ActCreateUser && rec.Err == nil && rec.Decision == "" {
					id = a.idOf(ctx, login)
				}
				return string(t.Kind), id, login
			}
			kind, id = auditTargetOf(t)
			return kind, id, ""
		}
	}
	kind, id = guessAuditTarget(rec)
	return kind, id, ""
}

func (a *appAuth) idOf(ctx context.Context, login string) string {
	dir := a.web().dir
	if dir == nil {
		return ""
	}
	u, err := dir.ByLogin(ctx, login)
	if err != nil {
		return ""
	}
	return u.ID
}

func guessAuditTarget(rec kernel.Audit) (kind, id string) {
	var body map[string]any
	if raw := rec.RequestJSON(); raw != "" {
		_ = json.Unmarshal([]byte(raw), &body)
	}
	field := func(names ...string) string {
		for _, n := range names {
			if v, ok := body[n].(string); ok && v != "" {
				return v
			}
		}
		return ""
	}
	if user := field("userId", "user_id"); user != "" {
		return identity.AuditTargetUser, user
	}
	if sk, sid := field("subjectKind", "subject_kind"), field("subjectId", "subject_id"); sk != "" && sid != "" {
		return sk, sid
	}
	if team := field("teamId", "team_id"); team != "" {
		return auditTargetTeam, team
	}
	switch p := rec.Procedure; {
	case strings.HasPrefix(p, "sys:auth:users:"):
		if id := field("id"); id != "" {
			return identity.AuditTargetUser, id
		}
	case strings.HasPrefix(p, "sys:auth:teams:"):
		if id := field("id"); id != "" {
			return auditTargetTeam, id
		}
	case strings.HasPrefix(p, "sys:auth:me:"), strings.HasPrefix(p, "sys:auth:tokens:"), strings.HasPrefix(p, "sys:auth:notices:"),
		p == "sys:auth:revoke", p == "sys:auth:logout", p == "sys:auth:sessions:endAll":
		if rec.Principal.Kind == kernel.User || rec.Principal.Kind == kernel.Service {
			return identity.AuditTargetUser, rec.Principal.ID
		}
	}
	return "", ""
}
