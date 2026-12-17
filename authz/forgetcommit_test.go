package authz

import (
	"context"
	"testing"

	"github.com/tradalab/scorix/kernel"
)

func TestADecisionCachedWhileAWriteIsUncommittedIsForgottenOnCommit(t *testing.T) {
	e := &fakeEngine{allow: map[string]bool{"ana doc.read doc:1": true}}
	a := New(failingWrites{e}, Options{})
	doc := kernel.Resource{Type: "doc", ID: "1"}
	var queued []func(context.Context)
	unit := kernel.WithCommit(context.Background(), func(fn func(context.Context)) { queued = append(queued, fn) })
	_ = a.Writer().Revoke(unit, Tuple{})
	if err := a.AllowOn(context.Background(), ana, "doc.read", doc); err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	e.allow = nil
	e.mu.Unlock()
	for _, fn := range queued {
		fn(context.Background())
	}
	if err := a.AllowOn(context.Background(), ana, "doc.read", doc); err == nil {
		t.Fatal("an allow cached before the revoke committed outlived the commit")
	}
}
