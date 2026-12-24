//go:build darwin && !ios

package wkwebview

import (
	"fmt"
	"regexp"
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/ebitengine/purego/objc"

	"github.com/tradalab/scorix/internal/mac"
	"github.com/tradalab/scorix/logger"

	"github.com/tradalab/scorix/webview"
	"github.com/tradalab/scorix/window"
)

var (
	_ window.Driver  = driver{}
	_ window.Runtime = (*rt)(nil)
	_ window.Manager = (*manager)(nil)
	_ window.Window  = (*win)(nil)
	_ webview.View   = (*view)(nil)
)

func New() window.Driver { return driver{} }

// AppKit only works on the process's first thread, and Go only promises the main
// goroutine STARTS there: by the time Run locks it, setup may have parked and
// resumed it on another thread, and NSApplication then runs off the main thread.
// Locking during package init keeps the main goroutine on thread 0 from the start.
func init() { runtime.LockOSThread() }

type driver struct{}

func (driver) Name() string { return "wkwebview" }

func (driver) NewRuntime(cfg window.RuntimeConfig) (window.Runtime, error) {
	if err := initObjC(); err != nil {
		return nil, fmt.Errorf("wkwebview: load frameworks: %w", err)
	}
	r := &rt{
		manager:  &manager{byID: map[window.ID]*win{}},
		events:   map[window.RuntimeEvent][]func(){},
		schemes:  map[string]webview.SchemeHandler{},
		external: cfg.OpenExternal,
	}
	r.manager.rt = r

	// One runtime per process - same constraint as the webview2 backend (the
	// ObjC delegate classes are registered process-wide).
	activeMu.Lock()
	defer activeMu.Unlock()
	if activeRT != nil {
		return nil, fmt.Errorf("wkwebview: only one Runtime per process")
	}
	activeRT = r
	return r, nil
}

var (
	activeMu sync.Mutex
	activeRT *rt
)

type rt struct {
	manager *manager
	app     objc.ID // NSApplication

	mu      sync.Mutex
	events  map[window.RuntimeEvent][]func()
	schemes map[string]webview.SchemeHandler

	external func(url string)

	quitting atomic.Bool
}

// Run starts NSApplication's event loop. Must be called from the main
// goroutine (AppKit requires the process main thread).
func (r *rt) Run() error {
	runtime.LockOSThread()

	r.app = objc.ID(cls("NSApplication")).Send(sel("sharedApplication"))
	r.app.Send(sel("setActivationPolicy:"), nsApplicationActivationPolicyRegular)

	delegate, err := newAppDelegate()
	if err != nil {
		return err
	}
	r.app.Send(sel("setDelegate:"), delegate)
	installMenuBar(r.app, nil)
	activateApp(r.app)

	r.app.Send(sel("run")) // blocks until stop:
	return nil
}

// Quit stops the event loop. -stop: only takes effect on the next event, so a
// no-op event is posted to wake the loop. (-terminate: would exit the process
// and skip Go-side shutdown, so it's avoided.)
//
// It runs once: Cmd+Q pressed twice, or the last window closing while a quit is
// already under way, must not fire BeforeQuit again.
func (r *rt) Quit() {
	if r.quitting.Swap(true) {
		return
	}
	r.fire(window.RuntimeBeforeQuit)
	dispatchMain(func() {
		r.app.Send(sel("stop:"), objc.ID(0))
		ev := msgSendEvent(objc.ID(cls("NSEvent")),
			sel("otherEventWithType:location:modifierFlags:timestamp:windowNumber:context:subtype:data1:data2:"),
			nsEventTypeApplicationDefined, nsPoint{}, 0, 0, 0, 0, 0, 0, 0)
		r.app.Send(sel("postEvent:atStart:"), ev, true)
	})
}

func (r *rt) Dispatch(fn func()) { dispatchMain(fn) }

func (r *rt) Windows() window.Manager { return r.manager }

// A custom scheme name: RFC 3986 syntax, lower case as WebKit compares it.
var schemeName = regexp.MustCompile(`^[a-z][a-z0-9+.-]*$`)

// RegisterScheme refuses names WebKit will not take: setURLSchemeHandler:forURLScheme:
// raises for an invalid name and for any scheme WebKit handles itself (http,
// https, file, about, data, blob ...), and that exception aborts the process as
// the first window is created.
func (r *rt) RegisterScheme(scheme string, h webview.SchemeHandler) {
	if !schemeName.MatchString(scheme) || isYes(objc.ID(cls("WKWebView")), "handlesURLScheme:", nsString(scheme)) {
		logger.Error("wkwebview: scheme not registered, WebKit only takes a custom scheme", "scheme", scheme)
		return
	}
	r.mu.Lock()
	r.schemes[scheme] = h
	r.mu.Unlock()
}

func (r *rt) On(evt window.RuntimeEvent, fn func()) {
	r.mu.Lock()
	r.events[evt] = append(r.events[evt], fn)
	r.mu.Unlock()
}

func (r *rt) fire(evt window.RuntimeEvent) {
	r.mu.Lock()
	fns := append([]func(){}, r.events[evt]...)
	r.mu.Unlock()
	for _, fn := range fns {
		fn()
	}
}

var (
	appDelegateOnce sync.Once
	appDelegateErr  error
)

// The app delegate. Each callback hands app code to the main queue instead of
// running it inside AppKit's own call: a ready handler that waits on the main
// thread would otherwise deadlock inside applicationDidFinishLaunching:.
func newAppDelegate() (objc.ID, error) {
	appDelegateOnce.Do(func() {
		_, appDelegateErr = mac.DefineClass(
			"ScorixAppDelegate",
			cls("NSObject"),
			[]string{"NSApplicationDelegate"},
			[]objc.MethodDef{
				{
					Cmd: sel("applicationDidFinishLaunching:"),
					Fn: func(self objc.ID, _ objc.SEL, _ objc.ID) {
						defer recoverCB("applicationDidFinishLaunching")
						if rt := currentRT(); rt != nil {
							rt.fire(window.RuntimeReady)
						}
					},
				},
				{
					// Cancel, then quit our own way: Quit stops the run loop and the
					// Go side shuts down before the process exits. Terminating here
					// would exit from inside AppKit and skip that. (NSTerminateLater
					// is not a way out: AppKit waits for the reply in a nested modal
					// loop, and stop: there ends that loop, not the app's.) The cost
					// is that a logout reports this app as having cancelled it.
					Cmd: sel("applicationShouldTerminate:"),
					Fn: func(self objc.ID, _ objc.SEL, _ objc.ID) uint64 {
						defer recoverCB("applicationShouldTerminate:")
						if rt := currentRT(); rt != nil {
							go rt.Quit()
						}
						return nsTerminateCancel
					},
				},
				{
					// Keep running with zero windows is decided by US (quit on
					// last close happens in the window delegate), so AppKit's
					// own auto-termination must be off.
					Cmd: sel("applicationShouldTerminateAfterLastWindowClosed:"),
					Fn: func(self objc.ID, _ objc.SEL, _ objc.ID) bool {
						return false
					},
				},
			},
		)
	})
	if appDelegateErr != nil {
		return 0, fmt.Errorf("wkwebview: app delegate: %w", appDelegateErr)
	}
	d := objc.ID(cls("ScorixAppDelegate")).Send(sel("new"))
	if d == 0 {
		return 0, fmt.Errorf("wkwebview: app delegate: +new answered nil")
	}
	return d, nil
}

func currentRT() *rt {
	activeMu.Lock()
	defer activeMu.Unlock()
	return activeRT
}

// activateApp brings the app forward. activateIgnoringOtherApps: is deprecated on
// macOS 14 but still forces activation, which a just-launched app needs. Its
// replacement, activate, is cooperative: while another app (a terminal, the CI
// runner) is frontmost it may leave this one inactive, and then the page never
// gets keyboard focus: the likely reason the macOS e2e Cmd+A/Cmd+C test failed.
func activateApp(app objc.ID) {
	app.Send(sel("activateIgnoringOtherApps:"), true)
}
