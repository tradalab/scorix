//go:build darwin && !ios

package wkwebview

import "github.com/tradalab/scorix/logger"

// recoverCB contains a panic crossing the Objective-C callback boundary, where
// unwinding through the ObjC runtime is undefined behavior. Every callback that
// runs app code must defer it; the callback then returns its zero value.
func recoverCB(where string) {
	if r := recover(); r != nil {
		logger.Error("wkwebview: recovered panic in C callback", "where", where, "panic", r)
	}
}

// recoverCBThen is recoverCB for a callback whose zero value is the wrong answer
// after a panic: then sets the named result instead (a windowShouldClose: that
// answered NO would leave a window nobody can close).
func recoverCBThen(where string, then func()) {
	if r := recover(); r != nil {
		logger.Error("wkwebview: recovered panic in C callback", "where", where, "panic", r)
		then()
	}
}
