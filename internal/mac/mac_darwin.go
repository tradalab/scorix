//go:build darwin && !ios

// Package mac is the Objective-C runtime access shared by the macOS modules
// (status bar, notifications) through purego, with no CGO.
//
// It is also the one place classes are defined (DefineClass), protocols looked up
// (Protocols), blocks built and invoked (NewBlock, CallBlock), super sends made
// (SendSuper), typed results read (Send) and work queued on the main thread
// (DispatchMain). internal/driver/wkwebview adds only WebKit and its own
// struct-argument msgSend shapes on top. A test in internal/layers keeps the raw
// purego calls for all of these out of every other package.
package mac

import (
	"runtime"
	"strings"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
	"github.com/tradalab/scorix/logger"
)

// Size is NSSize/CGSize on 64-bit.
type Size struct{ W, H float64 }

var (
	once    sync.Once
	initErr error

	mainQueue    uintptr
	dispatchAsyn func(q, ctx, work uintptr)
	workCallback uintptr

	// objc_msgSend bound under several Go signatures, which is purego's
	// documented way to pass arguments the variadic objc.Send cannot carry:
	// floats, structs and explicit widths.
	sendStr      func(objc.ID, objc.SEL, string) objc.ID
	sendFloat    func(objc.ID, objc.SEL, float64) objc.ID
	sendSize     func(objc.ID, objc.SEL, Size)
	sendBytesLen func(objc.ID, objc.SEL, unsafe.Pointer, uint64) objc.ID
	sendOptsBlk  func(objc.ID, objc.SEL, uint64, uintptr) objc.ID
	// objc_msgSendSuper takes a struct objc_super * naming the superclass to
	// start the lookup from.
	sendSuperID func(*objcSuper, objc.SEL, objc.ID) uint64

	poolPush func() uintptr
	poolPop  func(uintptr)
)

// Init is safe from any goroutine and any number of times.
func Init() error {
	once.Do(func() {
		flags := purego.RTLD_GLOBAL | purego.RTLD_NOW
		if _, err := purego.Dlopen("/System/Library/Frameworks/Cocoa.framework/Cocoa", flags); err != nil {
			initErr = err
			return
		}
		// Not fatal: an app that only wants a status item must still start when
		// notifications are unavailable.
		if _, err := purego.Dlopen(
			"/System/Library/Frameworks/UserNotifications.framework/UserNotifications", flags); err != nil {
			logger.Warn("mac: UserNotifications not loaded, notifications fall back", "err", err)
		}
		libobjc, err := purego.Dlopen("/usr/lib/libobjc.A.dylib", flags)
		if err != nil {
			initErr = err
			return
		}
		purego.RegisterLibFunc(&sendStr, libobjc, "objc_msgSend")
		purego.RegisterLibFunc(&sendFloat, libobjc, "objc_msgSend")
		purego.RegisterLibFunc(&sendSize, libobjc, "objc_msgSend")
		purego.RegisterLibFunc(&sendBytesLen, libobjc, "objc_msgSend")
		purego.RegisterLibFunc(&sendOptsBlk, libobjc, "objc_msgSend")
		purego.RegisterLibFunc(&sendSuperID, libobjc, "objc_msgSendSuper")
		purego.RegisterLibFunc(&poolPush, libobjc, "objc_autoreleasePoolPush")
		purego.RegisterLibFunc(&poolPop, libobjc, "objc_autoreleasePoolPop")

		libSystem, err := purego.Dlopen("/usr/lib/libSystem.B.dylib", flags)
		if err != nil {
			initErr = err
			return
		}
		purego.RegisterLibFunc(&dispatchAsyn, libSystem, "dispatch_async_f")
		// dispatch_get_main_queue() is a macro over _dispatch_main_q; the queue IS
		// the symbol's address.
		mq, err := purego.Dlsym(libSystem, "_dispatch_main_q")
		if err != nil {
			initErr = err
			return
		}
		mainQueue = mq
		workCallback = purego.NewCallback(func(ctx uintptr) uintptr {
			defer Recover("dispatchTask")
			runTask(ctx)
			return 0
		})
	})
	return initErr
}

var (
	taskMu  sync.Mutex
	taskSeq uintptr
	tasks   = map[uintptr]func(){}
)

// DispatchMain queues fn on the main run loop. Every AppKit call must go through
// it: a status item touched off the main thread corrupts the menu bar rather
// than failing. The queue drains only once NSApplication runs, so work posted
// before launch is held, not lost.
//
// It initialises on demand because IPC reaches it from OnLoad, before OnStart
// has called Init. Dropping the work is the right failure: the alternative is a
// nil call that kills the process on a JS message.
func DispatchMain(fn func()) {
	if err := Init(); err != nil {
		logger.Error("mac: cannot reach the main queue, work dropped", "err", err)
		return
	}
	taskMu.Lock()
	taskSeq++
	id := taskSeq
	tasks[id] = fn
	taskMu.Unlock()
	dispatchAsyn(mainQueue, id, workCallback)
}

func runTask(id uintptr) {
	taskMu.Lock()
	fn := tasks[id]
	delete(tasks, id)
	taskMu.Unlock()
	if fn != nil {
		fn()
	}
}

// Recover contains a panic before it unwinds through the Objective-C runtime,
// which is undefined behavior. Every callback running app code must defer it.
func Recover(where string) {
	if r := recover(); r != nil {
		logger.Error("mac: recovered panic in C callback", "where", where, "panic", r)
	}
}

// withPool runs fn inside an autorelease pool. A Go goroutine is not an AppKit
// thread and carries no pool of its own, so any autoreleased object created off
// the main queue leaks and the runtime logs about it.
// The thread is pinned because a pool belongs to the thread that pushed it, and
// objc_autoreleasePoolPop on a token from another thread is a SIGSEGV.
func withPool(fn func()) {
	if poolPush == nil || poolPop == nil {
		fn()
		return
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	p := poolPush()
	defer poolPop(p)
	fn()
}

var sels sync.Map // name -> objc.SEL

// Sel is cached: sel_registerName takes the runtime lock on every call, and this
// runs for every message the package sends.
func Sel(name string) objc.SEL {
	if v, ok := sels.Load(name); ok {
		return v.(objc.SEL)
	}
	s := objc.RegisterName(name)
	sels.Store(name, s)
	return s
}

// Class is the class object, the receiver for a +method.
func Class(name string) objc.ID { return objc.ID(objc.GetClass(name)) }

// NSString never answers nil: see ValidUTF8. An empty string stands in when the
// runtime still refuses, because nil is what turns a bad title into a crash.
func NSString(s string) objc.ID {
	if err := Init(); err != nil {
		return 0
	}
	if str := sendStr(Class("NSString"), Sel("stringWithUTF8String:"), ValidUTF8(s)); str != 0 {
		return str
	}
	return Class("NSString").Send(Sel("string"))
}

type objcSuper struct {
	receiver   objc.ID
	superClass objc.Class
}

// SendSuper sends cmd(arg) to self starting the lookup at superClass, and returns
// the raw result register (mask with &1 for a BOOL).
//
// purego's objc.SendSuper derives the superclass from object_getClass(self) at
// call time. Once anything key-value observes the object its isa is a dynamic
// NSKVONotifying_ subclass, "super" resolves back to the overriding class and
// the override calls itself until the stack runs out. Naming the class that
// defines the override is how Objective-C itself compiles super.
func SendSuper(self objc.ID, superClass objc.Class, cmd objc.SEL, arg objc.ID) uint64 {
	if err := Init(); err != nil || self == 0 || superClass == 0 {
		return 0
	}
	return sendSuperID(&objcSuper{receiver: self, superClass: superClass}, cmd, arg)
}

// IsMainThread is +[NSThread isMainThread].
func IsMainThread() bool {
	if err := Init(); err != nil {
		return false
	}
	return Send[uint64](Class("NSThread"), Sel("isMainThread"))&1 == 1
}

// RunOnMain runs fn now when already on the main thread and queues it otherwise.
// For setup that must happen before the run loop starts (a delegate AppKit has to
// see at launch): a queued fn only runs once NSApplication drains the queue.
//
// Run directly, fn gets a pool of its own: before [NSApp run] the main thread has
// none, and anything fn autoreleases would leak with a runtime warning.
func RunOnMain(fn func()) {
	if IsMainThread() {
		withPool(fn)
		return
	}
	DispatchMain(fn)
}

func GoString(str objc.ID) string {
	if str == 0 {
		return ""
	}
	p := Send[uintptr](str, Sel("UTF8String"))
	if p == 0 {
		return ""
	}
	var n int
	for *(*byte)(unsafe.Pointer(p + uintptr(n))) != 0 {
		n++
	}
	return string(unsafe.Slice((*byte)(unsafe.Pointer(p)), n))
}

// NSData copies b, so the Go slice is free to move afterwards.
func NSData(b []byte) objc.ID {
	if len(b) == 0 {
		return 0
	}
	return sendBytesLen(Class("NSData"), Sel("dataWithBytes:length:"),
		unsafe.Pointer(&b[0]), uint64(len(b)))
}

func SendFloat(id objc.ID, s objc.SEL, f float64) objc.ID { return sendFloat(id, s, f) }

func SendSize(id objc.ID, s objc.SEL, sz Size) { sendSize(id, s, sz) }

// SendOptionsBlock is the shape of requestAuthorizationWithOptions:completionHandler:.
func SendOptionsBlock(id objc.ID, s objc.SEL, opts uint64, block uintptr) objc.ID {
	return sendOptsBlk(id, s, opts, block)
}

var (
	bundleOnce sync.Once
	bundleID   string
)

// BundleID is empty for a binary that is not inside a .app. Notification APIs
// raise an Objective-C exception rather than returning an error there, and an
// exception crossing purego is a crash, so callers must check first.
//
// Computed once: it is asked on every Notify from an ordinary goroutine, where
// each call would otherwise strand an NSString.
func BundleID() string {
	bundleOnce.Do(func() {
		withPool(func() {
			b := Class("NSBundle").Send(Sel("mainBundle"))
			if b == 0 {
				return
			}
			// A bare binary can carry an identifier of its own (an embedded
			// __info_plist section) without being an app bundle, and the
			// notification center still raises for it.
			if !strings.HasSuffix(GoString(b.Send(Sel("bundlePath"))), ".app") {
				return
			}
			bundleID = GoString(b.Send(Sel("bundleIdentifier")))
		})
	})
	return bundleID
}
