package kernel

import (
	"context"
	"testing"
)

func TestAfterCommitWaitsForTheUnitAndRunsAtOnceOutsideOne(t *testing.T) {
	ran := 0
	AfterCommit(context.Background(), func(context.Context) { ran++ })
	if ran != 1 {
		t.Fatalf("outside a unit ran %d times, want 1", ran)
	}
	var queued []func(context.Context)
	ctx := WithCommit(context.Background(), func(fn func(context.Context)) { queued = append(queued, fn) })
	AfterCommit(ctx, func(context.Context) { ran++ })
	if ran != 1 || len(queued) != 1 {
		t.Fatalf("inside a unit ran at once: ran %d, queued %d", ran, len(queued))
	}
}
