package auth

import (
	"context"
	"testing"

	"github.com/tradalab/scorix/auth/authz/local"
	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/authz"
)

type remoteGrants struct{ tuples []authz.Tuple }

func (r *remoteGrants) Check(context.Context, authz.Request) (authz.Decision, error) {
	return authz.Decision{}, nil
}
func (r *remoteGrants) Grant(_ context.Context, t authz.Tuple) error {
	r.tuples = append(r.tuples, t)
	return nil
}
func (r *remoteGrants) Revoke(_ context.Context, t authz.Tuple) error {
	for i, have := range r.tuples {
		if have.Subject.ID == t.Subject.ID && have.Resource.ID == t.Resource.ID && have.Relation == t.Relation {
			r.tuples = append(r.tuples[:i], r.tuples[i+1:]...)
			break
		}
	}
	return nil
}
func (r *remoteGrants) Tuples(_ context.Context, q authz.TupleQuery) ([]authz.Tuple, string, error) {
	var out []authz.Tuple
	for _, t := range r.tuples {
		if t.Subject.Type == q.Subject.Type && t.Subject.ID == q.Subject.ID {
			out = append(out, t)
		}
	}
	return out, "", nil
}

func TestARemoteEnginesGrantsOfADeletedUserAreRevokedThroughTheOutboxNotInsideTheDelete(t *testing.T) {
	ctx := context.Background()
	remote := &remoteGrants{}
	ana := authz.Entity{Type: string(identity.SubjectUser), ID: "ana"}
	_ = remote.Grant(ctx, authz.Tuple{Subject: ana, Relation: "owner", Resource: authz.Entity{Type: "doc", ID: "1"}})
	w := &webAuth{grants: remote}
	if g := grantsInUnit(w, remote); g != nil {
		t.Fatal("a remote engine's grants were handed to the delete's unit of work")
	}
	sink, accept := w.durable.Sinks[grantsSinkName], w.durable.Accept[grantsSinkName]
	if sink == nil || accept == nil || accept(identity.Event{Type: identity.EventSignInSucceeded, User: "ana"}) {
		t.Fatal("no outbox sink takes only user.deleted to the remote engine")
	}
	deleted := identity.Event{Type: identity.EventUserDeleted, User: "ana"}
	if !accept(deleted) || sink(ctx, deleted) != nil || len(remote.tuples) != 0 {
		t.Fatalf("user.deleted left grants %v", remote.tuples)
	}
	_ = remote.Grant(ctx, authz.Tuple{Subject: authz.Entity{Type: string(identity.SubjectTeam), ID: "writers"}, Relation: "owner", Resource: authz.Entity{Type: "doc", ID: "1"}})
	gone := identity.Event{Type: identity.EventTeamDeleted, Data: map[string]any{"team": "writers"}}
	if !accept(gone) || sink(ctx, gone) != nil || len(remote.tuples) != 0 {
		t.Fatalf("team.deleted left grants %v", remote.tuples)
	}
	inStore := local.New(nil, local.Stores{})
	w = &webAuth{grants: remote}
	if g := grantsInUnit(w, inStore); g == nil || w.durable != nil {
		t.Fatal("the in-store engine lost its in-unit revoke")
	}
}
