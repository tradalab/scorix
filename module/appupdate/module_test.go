package appupdate

import (
	"context"
	"testing"

	"github.com/tradalab/scorix/fault"
)

func TestEveryCallIsUnavailableOffAndroid(t *testing.T) {
	m := New()
	if _, err := m.Check(context.Background()); fault.CodeOf(err) != fault.CodeUnavailable {
		t.Errorf("Check err = %v", err)
	}
	if _, err := m.Start(context.Background(), StartRequest{Mode: "flexible"}); fault.CodeOf(err) != fault.CodeUnavailable {
		t.Errorf("Start err = %v", err)
	}
	if err := m.Complete(context.Background()); fault.CodeOf(err) != fault.CodeUnavailable {
		t.Errorf("Complete err = %v", err)
	}
}

func TestStartRefusesAnUnknownMode(t *testing.T) {
	if _, err := New().Start(context.Background(), StartRequest{Mode: "silent"}); fault.CodeOf(err) != "invalid_request" {
		t.Fatalf("err = %v, want invalid_request", err)
	}
}
