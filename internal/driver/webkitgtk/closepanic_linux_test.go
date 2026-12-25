//go:build linux && !android

package webkitgtk

import (
	"testing"

	"github.com/tradalab/scorix/window"
)

func TestAPanickingCloseHandlerNeitherStopsTheOthersNorTheCloseItself(t *testing.T) {
	second := 0
	w := &win{events: map[window.Event][]func(window.EventData){window.EventClose: {
		func(window.EventData) { panic("handler bug") },
		func(window.EventData) { second++ },
	}}}
	if w.fireClose() {
		t.Error("a panic vetoed the close")
	}
	if !w.closeFired {
		t.Error("the close is not marked as fired, so destroying the window fires it again")
	}
	w.fire(window.EventClose)
	if second != 2 {
		t.Errorf("the handler after the panicking one ran %d times, want 2", second)
	}
}
