package auth

import (
	"context"
	"maps"

	"github.com/tradalab/scorix/auth/authz/local"
	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/events"
	"github.com/tradalab/scorix/auth/internal/web"
	"github.com/tradalab/scorix/authz"
)

const grantsSinkName = "scorix.grants"

func deletedSubject(e identity.Event) (identity.SubjectKind, string) {
	switch e.Type {
	case identity.EventUserDeleted:
		return identity.SubjectUser, e.User
	case identity.EventTeamDeleted:
		team, _ := e.Data["team"].(string)
		return identity.SubjectTeam, team
	}
	return "", ""
}

func grantsInUnit(w *webAuth, engine authz.Engine) authz.Writer {
	if w.grants == nil {
		return nil
	}
	if _, inStore := engine.(*local.Engine); inStore {
		return w.grants
	}
	g := w.grants
	sinks := map[string]func(context.Context, identity.Event) error{}
	var accept map[string]func(identity.Event) bool
	if w.durable != nil {
		sinks, accept = maps.Clone(w.durable.Sinks), maps.Clone(w.durable.Accept)
	}
	if accept == nil {
		accept = map[string]func(identity.Event) bool{}
	}
	sinks[grantsSinkName] = func(ctx context.Context, e identity.Event) error {
		kind, id := deletedSubject(e)
		return web.RevokeGrantsOf(ctx, g, kind, id)
	}
	accept[grantsSinkName] = func(e identity.Event) bool {
		_, id := deletedSubject(e)
		return id != ""
	}
	w.durable = &events.Dispatcher{Sinks: sinks, Accept: accept}
	return nil
}
