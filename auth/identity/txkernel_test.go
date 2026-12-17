package identity

import (
	"context"
	"testing"

	"github.com/tradalab/scorix/kernel"
)

func TestKernelAfterCommitInsideAUnitWaitsForTheUnitToEnd(t *testing.T) {
	ran := false
	ctx, end := Atomic(context.Background())
	kernel.AfterCommit(ctx, func(context.Context) { ran = true })
	if ran {
		t.Fatal("kernel.AfterCommit ran before the unit ended")
	}
	var err error
	end(&err)
	if !ran || err != nil {
		t.Fatalf("after the unit ended: ran %v, %v", ran, err)
	}
}
