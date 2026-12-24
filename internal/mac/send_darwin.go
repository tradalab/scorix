//go:build darwin && !ios

package mac

import (
	"reflect"
	"sync"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
)

var (
	msgSendOnce sync.Once
	msgSendAddr uintptr
	sendFns     sync.Map // reflect.Type -> func(objc.ID, objc.SEL, ...any) T
)

// Send is objc.Send[T] without its per-call cost: purego's version builds a new
// trampoline with RegisterFunc (reflection and an allocation) on every message,
// and the driver sends one for each getter and every IPC frame. The binding is
// made once per result type here and reused; it is a plain func, safe from any
// goroutine.
//
// Struct results still go through objc.Send, which picks objc_msgSend_stret on
// amd64 where a large struct needs it.
func Send[T any](id objc.ID, sel objc.SEL, args ...any) T {
	t := reflect.TypeFor[T]()
	if t.Kind() == reflect.Struct {
		return objc.Send[T](id, sel, args...)
	}
	if f, ok := sendFns.Load(t); ok {
		return f.(func(objc.ID, objc.SEL, ...any) T)(id, sel, args...)
	}
	msgSendOnce.Do(func() {
		if lib, err := purego.Dlopen("/usr/lib/libobjc.A.dylib", purego.RTLD_GLOBAL|purego.RTLD_NOW); err == nil {
			msgSendAddr, _ = purego.Dlsym(lib, "objc_msgSend")
		}
	})
	if msgSendAddr == 0 {
		return objc.Send[T](id, sel, args...)
	}
	var fn func(objc.ID, objc.SEL, ...any) T
	purego.RegisterFunc(&fn, msgSendAddr)
	f, _ := sendFns.LoadOrStore(t, fn)
	return f.(func(objc.ID, objc.SEL, ...any) T)(id, sel, args...)
}
