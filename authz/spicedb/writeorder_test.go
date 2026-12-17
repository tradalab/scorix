package spicedb

import (
	"context"
	"testing"
	"time"

	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/authz/authztest"
)

func TestReadsAreAtLeastAsFreshAsTheLastCommittedWriteWhenWritesOverlap(t *testing.T) {
	f := newFake(authztest.Shared)
	committed, release := make(chan struct{}), make(chan struct{})
	f.afterWrite = func(token string) {
		if token == "zz" {
			close(committed)
			<-release
		}
	}
	e := serve(t, f, Options{})
	ctx := context.Background()
	first := make(chan error, 1)
	go func() { first <- e.Grant(ctx, authz.Tuple{Subject: user("cy"), Relation: "reader", Resource: connA}) }()
	<-committed
	second := make(chan error, 1)
	go func() { second <- e.Revoke(ctx, authz.Tuple{Subject: user("cy"), Relation: "reader", Resource: connA}) }()
	select {
	case err := <-second:
		second <- err
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if err := <-second; err != nil {
		t.Fatal(err)
	}
	if _, err := e.Check(ctx, authz.Request{Subject: user("cy"), Action: "connection.read", Resource: connA}); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if got := f.seen[len(f.seen)-1].GetAtLeastAsFresh().GetToken(); got != "zzz" {
		t.Fatalf("the read after the revoke asked at_least_as_fresh %q, want the revoke's token zzz", got)
	}
}
