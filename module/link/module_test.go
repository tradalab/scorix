package link

import (
	"context"
	"testing"

	"github.com/tradalab/scorix/fault"
)

func TestLaunchIsUnavailableOffAndroid(t *testing.T) {
	if _, err := New().Launch(context.Background()); fault.CodeOf(err) != fault.CodeUnavailable {
		t.Fatalf("Launch err = %v, want unavailable", err)
	}
}
