package worker

import (
	"errors"
	"fmt"
	"testing"
)

func TestAPermanentErrorSaysSoToOtherPackages(t *testing.T) {
	var p interface{ Permanent() bool }
	if err := fmt.Errorf("wrapped: %w", Permanent(errors.New("no"))); !errors.As(err, &p) || !p.Permanent() {
		t.Errorf("%v does not report Permanent", err)
	}
}
