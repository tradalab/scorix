//go:build darwin && !ios

package mac

import (
	"fmt"
	"strings"
	"sync"

	"github.com/ebitengine/purego/objc"
	"github.com/tradalab/scorix/logger"
)

// Protocols looks the named protocols up and leaves out any the runtime does not
// have. objc_getProtocol answers NULL for a protocol no loaded image has emitted
// yet - which depends on the macOS version - and purego hands that NULL to
// class_addProtocol, which accepts it. The class then carries a NULL in its
// protocol list and the first class_conformsToProtocol AppKit runs on it (when
// a window becomes key) reads protocol->flags at 0x44 and the process dies.
//
// Leaving a protocol out costs nothing: AppKit, WebKit and UserNotifications
// reach delegates through respondsToSelector:, not through conformance.
func Protocols(names ...string) []*objc.Protocol {
	out := make([]*objc.Protocol, 0, len(names))
	for _, n := range names {
		if p := objc.GetProtocol(n); p != nil {
			out = append(out, p)
			continue
		}
		missingProtocol(n)
	}
	return out
}

var missingOnce sync.Map

func missingProtocol(name string) {
	if _, seen := missingOnce.LoadOrStore(name, true); !seen {
		logger.Warn("mac: protocol not in the Objective-C runtime, class registered without it", "protocol", name)
	}
}

var defineMu sync.Mutex

// DefineClass registers an Objective-C class once per process and returns it.
// It is the only way scorix registers a class: it drops protocols the runtime
// lacks (see Protocols) and returns an error instead of a zero class, so a
// failure reaches the caller rather than surfacing later as a message to nil.
//
// It is serialised: objc_allocateClassPair answers nil to the loser of a race on
// one name, and purego never disposes a pair whose registration failed, so an
// unserialised second caller would get an error for a class that exists.
func DefineClass(name string, super objc.Class, protocols []string, methods []objc.MethodDef) (objc.Class, error) {
	defineMu.Lock()
	defer defineMu.Unlock()
	if c := objc.GetClass(name); c != 0 {
		return c, nil // registered earlier in this process
	}
	if super == 0 {
		return 0, fmt.Errorf("mac: define %s: superclass not found", name)
	}
	c, err := objc.RegisterClass(name, super, Protocols(protocols...), nil, methods)
	if err != nil {
		return 0, fmt.Errorf("mac: define %s: %w", name, err)
	}
	if c == 0 {
		return 0, fmt.Errorf("mac: define %s: the runtime returned no class", name)
	}
	return c, nil
}

// IsKind reports whether obj is an instance of the named class or a subclass.
// Ask it before sending a class-specific message to an object that came from
// outside (a script message body, a pasteboard item): an unrecognised selector
// raises an Objective-C exception, and one crossing purego aborts the process.
func IsKind(obj objc.ID, className string) bool {
	if obj == 0 {
		return false
	}
	c := objc.GetClass(className)
	if c == 0 {
		return false
	}
	return Send[uint64](obj, Sel("isKindOfClass:"), c)&1 == 1
}

// Responds reports whether obj answers sel: the check before calling an API a
// given macOS release may not have.
func Responds(obj objc.ID, name string) bool {
	if obj == 0 {
		return false
	}
	return Send[uint64](obj, Sel("respondsToSelector:"), Sel(name))&1 == 1
}

// ValidUTF8 is what NSString receives: stringWithUTF8String: answers nil for
// invalid UTF-8 (a title cut mid-character by byte slicing), and that nil then
// raises inside setTitle: or initWithTitle:action:keyEquivalent:.
func ValidUTF8(s string) string { return strings.ToValidUTF8(s, "\uFFFD") }
