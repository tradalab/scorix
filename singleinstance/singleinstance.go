// Package singleinstance lets one process per id run at a time on a machine, and hands a later
// launch's arguments to the one already running.
package singleinstance

import (
	"encoding/json"
	"errors"
	"os"
	"regexp"
)

// ErrAlreadyRunning is Acquire finding another process holding the id.
var ErrAlreadyRunning = errors.New("singleinstance: another instance is already running")

// Lock is held until Release or the process exits.
type Lock struct {
	release func()
}

func payload() []byte {
	b, err := json.Marshal(os.Args[1:])
	if err != nil {
		return []byte("[]")
	}
	return append(b, '\n')
}

func parsePayload(b []byte) []string {
	var args []string
	if json.Unmarshal(b, &args) != nil {
		return nil
	}
	return args
}

// Release lets another process take the id; calling it twice is harmless.
func (l *Lock) Release() {
	if l != nil && l.release != nil {
		l.release()
		l.release = nil
	}
}

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9._-]`)

func sanitize(id string) string {
	if id == "" {
		id = "scorix-app"
	}
	return unsafeName.ReplaceAllString(id, "_")
}
