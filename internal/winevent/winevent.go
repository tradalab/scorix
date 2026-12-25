package winevent

import (
	"github.com/tradalab/scorix/diag"
	"github.com/tradalab/scorix/window"
)

// Fire runs every handler, containing each one's panic, so app code can neither
// skip the handlers after it nor the native cleanup that follows the event.
func Fire(evt window.Event, fns []func(window.EventData), data window.EventData) {
	for _, fn := range fns {
		call(evt, fn, data)
	}
}

func call(evt window.Event, fn func(window.EventData), data window.EventData) {
	defer diag.Recover("window " + string(evt) + " handler")
	fn(data)
}
