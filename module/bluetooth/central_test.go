package bluetooth

import (
	"context"
	"testing"
	"time"

	"github.com/tradalab/scorix/fault"
)

const spp = "00001101-0000-1000-8000-00805F9B34FB"

func TestReceiveRefusesAWaitOutsideItsRangeBeforeAskingTheHost(t *testing.T) {
	for _, wait := range []time.Duration{-time.Millisecond, MaxReceiveWait + time.Second} {
		if _, err := Receive(context.Background(), "00:11:22:33:44:55", spp, wait); fault.CodeOf(err) != "invalid_request" {
			t.Errorf("Receive(wait %v) err = %v, want code invalid_request", wait, err)
		}
	}
}

func TestReceiveIsUnavailableWithoutAPhoneHost(t *testing.T) {
	if _, err := Receive(context.Background(), "00:11:22:33:44:55", spp, time.Second); fault.CodeOf(err) != fault.CodeUnavailable {
		t.Fatalf("Receive err = %v, want code unavailable", err)
	}
}
