package review

import (
	"context"
	"testing"

	"github.com/tradalab/scorix/fault"
)

func TestRequestIsUnavailableOffAndroid(t *testing.T) {
	if _, err := New().Request(context.Background()); fault.CodeOf(err) != fault.CodeUnavailable {
		t.Fatalf("Request err = %v, want code unavailable", err)
	}
}
