package memory_test

import (
	"github.com/tradalab/scorix/auth/identity"

	"context"
	"testing"
	"time"

	"github.com/tradalab/scorix/auth/identity/memory"
	"github.com/tradalab/scorix/kernel"
)

func TestTheMemoryBusDeliversToEverySubscriberUntilItStops(t *testing.T) {
	b := memory.NewBus()
	var got []string
	stop1 := b.Subscribe(func(kind, id string) { got = append(got, "1:"+kind+":"+id) })
	stop2 := b.Subscribe(func(kind, id string) { got = append(got, "2:"+kind+":"+id) })
	_ = b.Publish(context.Background(), identity.InvalidateStamp, "ana")
	stop1()
	_ = b.Publish(context.Background(), identity.InvalidateDecisions, "")
	stop2()
	_ = b.Publish(context.Background(), identity.InvalidateAll, "")
	if len(got) != 3 || got[2] != "2:authz:" {
		t.Fatalf("deliveries %v", got)
	}
}

func TestStampsSharingABusForgetTogetherAndDropAllOnInvalidateAll(t *testing.T) {
	ctx := context.Background()
	users := memory.NewUsers()
	if err := users.Create(ctx, identity.User{ID: "u1", Login: "ana", Stamp: "a"}); err != nil {
		t.Fatal(err)
	}
	bus := memory.NewBus()
	here := &identity.UserStamps{Users: users, Bus: bus, TTL: time.Hour}
	there := &identity.UserStamps{Users: users, Bus: bus, TTL: time.Hour}
	defer here.Listen()()
	defer there.Listen()()
	p := kernel.Principal{Kind: kernel.User, ID: "u1"}
	if _, err := there.Stamp(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err := users.Update(ctx, identity.User{ID: "u1", Login: "ana", Stamp: "b"}); err != nil {
		t.Fatal(err)
	}
	here.Forget("u1")
	if s, _ := there.Stamp(ctx, p); s != "b" {
		t.Fatalf("the other replica kept stamp %q", s)
	}
	if err := users.Update(ctx, identity.User{ID: "u1", Login: "ana", Stamp: "c"}); err != nil {
		t.Fatal(err)
	}
	_ = bus.Publish(ctx, identity.InvalidateAll, "")
	if s, _ := there.Stamp(ctx, p); s != "c" {
		t.Fatalf("InvalidateAll kept stamp %q", s)
	}
}
