package events

import (
	"context"
	"testing"
	"time"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/memory"
)

func TestASinkWithAnAcceptFilterGetsOnlyTheEventsItAccepts(t *testing.T) {
	ctx := context.Background()
	o := &memory.Outbox{}
	nop := func(context.Context, identity.Event) error { return nil }
	d := &Dispatcher{Sinks: map[string]func(context.Context, identity.Event) error{"all": nop, "deletes": nop},
		Accept: map[string]func(identity.Event) bool{"deletes": func(e identity.Event) bool { return e.Type == identity.EventUserDeleted }}}
	d.Use(o)
	d.Events(ctx, identity.Event{Type: identity.EventUserCreated, User: "ana"})
	d.Events(ctx, identity.Event{Type: identity.EventUserDeleted, User: "ana"})
	got, err := o.Claim(ctx, time.Now().Add(time.Hour), time.Minute, 10)
	if err != nil {
		t.Fatal(err)
	}
	per := map[string][]string{}
	for _, e := range got {
		per[e.Sink] = append(per[e.Sink], e.Event.Type)
	}
	if len(per["all"]) != 2 || len(per["deletes"]) != 1 || per["deletes"][0] != identity.EventUserDeleted {
		t.Fatalf("outbox entries per sink = %v", per)
	}
}
