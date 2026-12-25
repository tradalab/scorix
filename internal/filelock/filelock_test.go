package filelock

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestASecondHolderWaitsForTheFirstAndGivesUpWithItsContext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "file.json")
	release, err := Acquire(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	soon, cancel := context.WithTimeout(t.Context(), 3*retryEvery)
	defer cancel()
	if _, err := Acquire(soon, path); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a second holder while the first holds: %v", err)
	}
	time.AfterFunc(retryEvery, release)
	again, err := Acquire(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	again()
}
