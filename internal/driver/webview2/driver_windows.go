//go:build windows

package webview2

import (
	"fmt"
	"os"
	goruntime "runtime"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/tradalab/scorix/internal/winevent"
	"github.com/tradalab/scorix/webview"
	"github.com/tradalab/scorix/window"
)

var (
	_ window.Driver  = driver{}
	_ window.Runtime = (*runtime)(nil)
	_ window.Manager = (*manager)(nil)
	_ window.Window  = (*win)(nil)
)

func New() window.Driver { return driver{} }

type driver struct{}

func (driver) Name() string { return "webview2" }

func (driver) NewRuntime(cfg window.RuntimeConfig) (window.Runtime, error) {
	r := &runtime{
		cfg:     cfg,
		events:  map[window.RuntimeEvent][]func(){},
		schemes: map[string]webview.SchemeHandler{},
	}
	r.manager = &manager{rt: r, byID: map[window.ID]*win{}, byHWND: map[windows.Handle]*win{}}
	return r, nil
}

var (
	user32   = windows.NewLazySystemDLL("user32.dll")
	kernel32 = windows.NewLazySystemDLL("kernel32.dll")

	procRegisterClassExW = user32.NewProc("RegisterClassExW")
	procCreateWindowExW  = user32.NewProc("CreateWindowExW")
	procDefWindowProcW   = user32.NewProc("DefWindowProcW")
	procShowWindow       = user32.NewProc("ShowWindow")
	procSetWindowPos     = user32.NewProc("SetWindowPos")
	procGetMessageW      = user32.NewProc("GetMessageW")
	procTranslateMessage = user32.NewProc("TranslateMessage")
	procDispatchMessageW = user32.NewProc("DispatchMessageW")
	procPostQuitMessage  = user32.NewProc("PostQuitMessage")
	procPostMessageW     = user32.NewProc("PostMessageW")
	procDestroyWindow    = user32.NewProc("DestroyWindow")
	procSetWindowTextW   = user32.NewProc("SetWindowTextW")
	procGetWindowRect    = user32.NewProc("GetWindowRect")
	procGetClientRect    = user32.NewProc("GetClientRect")
	procIsWindowVisible  = user32.NewProc("IsWindowVisible")
	procSetForegroundWin = user32.NewProc("SetForegroundWindow")
	procLoadCursorW      = user32.NewProc("LoadCursorW")
	procMonitorFromWin   = user32.NewProc("MonitorFromWindow")
	procGetMonitorInfoW  = user32.NewProc("GetMonitorInfoW")
	procGetWindowLongPtr = user32.NewProc("GetWindowLongPtrW")
	procSetWindowLongPtr = user32.NewProc("SetWindowLongPtrW")
	procLoadImageW       = user32.NewProc("LoadImageW")
	procSendMessageW     = user32.NewProc("SendMessageW")
	procDestroyIcon      = user32.NewProc("DestroyIcon")
	procReleaseCapture   = user32.NewProc("ReleaseCapture")
	procGetModuleHandleW = kernel32.NewProc("GetModuleHandleW")

	shell32             = windows.NewLazySystemDLL("shell32.dll")
	procExtractIconW    = shell32.NewProc("ExtractIconW")
	procDragAcceptFiles = shell32.NewProc("DragAcceptFiles")
	procDragQueryFileW  = shell32.NewProc("DragQueryFileW")
	procDragQueryPoint  = shell32.NewProc("DragQueryPoint")
	procDragFinish      = shell32.NewProc("DragFinish")
)

var iidController4 = windows.GUID{
	Data1: 0x97d418d5, Data2: 0xa426, Data3: 0x4e49,
	Data4: [8]byte{0xa1, 0x51, 0xe1, 0xa1, 0x0f, 0x32, 0x7d, 0x9e},
}

const (
	wsOverlappedWindow uintptr = 0x00CF0000
	wsPopup            uintptr = 0x80000000
	wsThickFrame       uintptr = 0x00040000 // resize border
	wsMaximizeBox      uintptr = 0x00010000
	wsExTopmost        uintptr = 0x00000008
	cwUseDefault       uintptr = 0x80000000 // CW_USEDEFAULT

	swHide       uintptr = 0
	swShowNormal uintptr = 1
	swMaximize   uintptr = 3
	swMinimize   uintptr = 6
	swRestore    uintptr = 9

	swpNoSize       uintptr = 0x0001
	swpNoMove       uintptr = 0x0002
	swpNoZOrder     uintptr = 0x0004
	swpNoActivate   uintptr = 0x0010
	swpFrameChanged uintptr = 0x0020

	gwlStyle                 = ^uintptr(15) // GWL_STYLE (-16)
	gwlExStyle               = ^uintptr(19) // GWL_EXSTYLE (-20)
	monitorToNearest uintptr = 2            // MONITOR_DEFAULTTONEAREST

	wmDestroy       uint32 = 0x0002
	wmMove          uint32 = 0x0003
	wmSize          uint32 = 0x0005
	wmClose         uint32 = 0x0010
	wmGetMinMaxInfo uint32 = 0x0024
	wmDpiChanged    uint32 = 0x02E0
	wmApp           uint32 = 0x8000
	wmSetIcon       uint32 = 0x0080

	wmDropFiles     uint32  = 0x0233 // WM_DROPFILES
	wmNCLButtonDown uint32  = 0x00A1 // WM_NCLBUTTONDOWN
	htCaption       uintptr = 2      // HTCAPTION

	wmHotkey         uint32 = 0x0312 // WM_HOTKEY
	wmSettingChange  uint32 = 0x001A // WM_SETTINGCHANGE
	wmPowerBroadcast uint32 = 0x0218 // WM_POWERBROADCAST

	pbtApmSuspend         uintptr = 0x4  // PBT_APMSUSPEND
	pbtApmResumeSuspend   uintptr = 0x7  // PBT_APMRESUMESUSPEND (user-triggered wake)
	pbtApmResumeAutomatic uintptr = 0x12 // PBT_APMRESUMEAUTOMATIC (any wake; fires before ResumeSuspend)

	iconSmall uintptr = 0 // ICON_SMALL (title bar / taskbar)
	iconBig   uintptr = 1 // ICON_BIG (alt-tab)

	imageIcon      uintptr = 1      // IMAGE_ICON
	lrLoadFromFile uintptr = 0x0010 // LR_LOADFROMFILE

	sizeMinimized uintptr = 1
	sizeMaximized uintptr = 2

	hwndMessage   = ^uintptr(2) // HWND_MESSAGE == (HWND)-3
	hwndTopmost   = ^uintptr(0) // HWND_TOPMOST == (HWND)-1
	hwndNoTopmost = ^uintptr(1) // HWND_NOTOPMOST == (HWND)-2

	colorWindow uintptr = 5     // COLOR_WINDOW; brush handle = COLOR_WINDOW+1
	idcArrow    uintptr = 32512 // IDC_ARROW
)

type wndClassExW struct {
	cbSize        uint32
	style         uint32
	lpfnWndProc   uintptr
	cbClsExtra    int32
	cbWndExtra    int32
	hInstance     windows.Handle
	hIcon         windows.Handle
	hCursor       windows.Handle
	hbrBackground windows.Handle
	lpszMenuName  *uint16
	lpszClassName *uint16
	hIconSm       windows.Handle
}

type tagPOINT struct{ x, y int32 }

type tagMSG struct {
	hwnd     windows.Handle
	message  uint32
	wParam   uintptr
	lParam   uintptr
	time     uint32
	pt       tagPOINT
	lPrivate uint32
}

type tagRECT struct{ left, top, right, bottom int32 }

type tagMINMAXINFO struct {
	ptReserved     tagPOINT
	ptMaxSize      tagPOINT
	ptMaxPosition  tagPOINT
	ptMinTrackSize tagPOINT
	ptMaxTrackSize tagPOINT
}

type monitorInfo struct {
	cbSize    uint32
	rcMonitor tagRECT
	rcWork    tagRECT
	dwFlags   uint32
}

var (
	classOnce   sync.Once
	className   = mustUTF16("ScorixWindowClass")
	wndProcCB   = windows.NewCallback(wndProc)
	activeMu    sync.Mutex
	activeRT    *runtime
	classRegErr error
)

func mustUTF16(s string) *uint16 {
	p, err := windows.UTF16PtrFromString(s)
	if err != nil {
		panic(err)
	}
	return p
}

func ensureClass() error {
	classOnce.Do(func() {
		hInst, _, _ := procGetModuleHandleW.Call(0)
		cursor, _, _ := procLoadCursorW.Call(0, idcArrow)
		wc := wndClassExW{
			lpfnWndProc:   wndProcCB,
			hInstance:     windows.Handle(hInst),
			hCursor:       windows.Handle(cursor),
			hbrBackground: windows.Handle(colorWindow + 1), // auto-erase to window color (no black)
			lpszClassName: className,
		}
		wc.cbSize = uint32(unsafe.Sizeof(wc))
		atom, _, err := procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))
		if atom == 0 {
			classRegErr = fmt.Errorf("RegisterClassEx: %w", err)
		}
	})
	return classRegErr
}

func createWindow(opts window.Options, messageOnly bool) (windows.Handle, error) {
	if err := ensureClass(); err != nil {
		return 0, err
	}
	hInst, _, _ := procGetModuleHandleW.Call(0)
	titlePtr := mustUTF16(opts.Title)

	var style, exStyle, parent uintptr
	if messageOnly {
		parent = hwndMessage
	} else {
		style = windowStyle(opts)
		if opts.AlwaysOnTop {
			exStyle |= wsExTopmost
		}
	}

	hwnd, _, err := procCreateWindowExW.Call(
		exStyle,
		uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(titlePtr)),
		style,
		cwUseDefault, cwUseDefault, 0, 0,
		parent, 0, hInst, 0,
	)
	if hwnd == 0 {
		return 0, fmt.Errorf("CreateWindowEx: %w", err)
	}
	if !messageOnly {
		setWindowIcon(windows.Handle(hwnd), opts.IconPath)
		applyTitlebarTheme(windows.Handle(hwnd), opts.Theme)
		applyBackdrop(windows.Handle(hwnd), opts.Backdrop)
	}
	return windows.Handle(hwnd), nil
}

// setWindowIcon sets the title-bar/taskbar icon from iconPath, or the exe's
// embedded icon when the file is absent (packaged builds). Best-effort.
func setWindowIcon(hwnd windows.Handle, iconPath string) {
	// DPI-scaled size (20/40 at 125%), not a fixed 16/32: else a small bitmap is
	// upscaled into a blur instead of downscaled from a larger .ico image.
	dpi := dpiForHWND(hwnd)
	smSize := 16 * dpi / defaultDPI
	bigSize := 32 * dpi / defaultDPI

	small := loadIconFromFile(iconPath, smSize, smSize)
	big := loadIconFromFile(iconPath, bigSize, bigSize)

	// Load the two slots separately so they never share (and double-free) an HICON.
	if small == 0 {
		small = exeIcon()
	}
	if big == 0 {
		big = exeIcon()
	}

	applyIcon(hwnd, iconSmall, small)
	applyIcon(hwnd, iconBig, big)
}

// applyIcon sets one WM_SETICON slot and frees the icon it replaced, so the
// WM_DPICHANGED re-scale doesn't leak a handle per monitor move.
func applyIcon(hwnd windows.Handle, which uintptr, icon windows.Handle) {
	if icon == 0 {
		return
	}
	prev, _, _ := procSendMessageW.Call(uintptr(hwnd), uintptr(wmSetIcon), which, uintptr(icon))
	if prev != 0 {
		procDestroyIcon.Call(prev)
	}
}

// loadIconFromFile loads a cx*cy HICON from an .ico on disk (0 on any failure).
func loadIconFromFile(path string, cx, cy int) windows.Handle {
	if path == "" {
		return 0
	}
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0
	}
	h, _, _ := procLoadImageW.Call(
		0,
		uintptr(unsafe.Pointer(p)),
		imageIcon,
		uintptr(cx), uintptr(cy),
		lrLoadFromFile,
	)
	return windows.Handle(h)
}

// exeIcon returns the first icon embedded in the running executable, or 0.
func exeIcon() windows.Handle {
	exe, err := os.Executable()
	if err != nil {
		return 0
	}
	p, err := windows.UTF16PtrFromString(exe)
	if err != nil {
		return 0
	}
	hInst, _, _ := procGetModuleHandleW.Call(0)
	// ExtractIcon: 1 = no icons, 0 = error; otherwise a valid HICON.
	h, _, _ := procExtractIconW.Call(hInst, uintptr(unsafe.Pointer(p)), 0)
	if h == 0 || h == 1 {
		return 0
	}
	return windows.Handle(h)
}

// dpiForHWND returns the window's monitor DPI (defaultDPI on pre-1607 Windows).
func dpiForHWND(hwnd windows.Handle) int {
	if procGetDpiForWindow.Find() != nil {
		return defaultDPI
	}
	d, _, _ := procGetDpiForWindow.Call(uintptr(hwnd))
	if d == 0 {
		return defaultDPI
	}
	return int(d)
}

// windowStyle maps Options to a Win32 window style. Frameless drops the
// caption/border (WS_POPUP); non-resizable drops the resize border + maximize box.
func windowStyle(opts window.Options) uintptr {
	if opts.Frameless {
		style := wsPopup
		if opts.Resizable {
			style |= wsThickFrame
		}
		return style
	}
	style := wsOverlappedWindow
	if !opts.Resizable {
		style &^= wsThickFrame | wsMaximizeBox
	}
	return style
}

// wndProc must take only uintptr-sized args (windows.NewCallback requirement).
func wndProc(hwnd, message, wParam, lParam uintptr) uintptr {
	// Invoked by DispatchMessage (C), where a Go panic is undefined behavior;
	// contain it so a handler bug can't crash the app.
	defer func() { _ = recover() }()
	activeMu.Lock()
	rt := activeRT
	activeMu.Unlock()

	if rt != nil {
		h := windows.Handle(hwnd)
		switch uint32(message) {
		case wmApp:
			rt.drainTasks()
			return 0
		case wmSize:
			if w := rt.manager.byHandle(h); w != nil {
				w.handleSize(wParam)
			}
			return 0
		case wmMove:
			if w := rt.manager.byHandle(h); w != nil {
				w.fire(window.EventMove)
			}
			return 0
		case wmGetMinMaxInfo:
			if w := rt.manager.byHandle(h); w != nil && w.applyMinMax(lParam) {
				return 0 // we set the limits; otherwise fall through to DefWindowProc
			}
		case wmDpiChanged:
			nr := (*tagRECT)(unsafe.Pointer(lParam))
			procSetWindowPos.Call(hwnd, 0, uintptr(nr.left), uintptr(nr.top),
				uintptr(nr.right-nr.left), uintptr(nr.bottom-nr.top), swpNoZOrder|swpNoActivate)
			// Re-scale the icon to the new DPI so it stays crisp across monitors.
			if w := rt.manager.byHandle(h); w != nil {
				setWindowIcon(h, w.opts.IconPath)
			}
			return 0
		case wmHotkey:
			rt.fireHotkey(wParam)
			return 0
		case wmSettingChange:
			if lParam != 0 && windows.UTF16PtrToString((*uint16)(unsafe.Pointer(lParam))) == "ImmersiveColorSet" {
				for _, ww := range rt.manager.All() {
					if w, ok := ww.(*win); ok {
						if t := w.theme(); t == "" || t == "system" {
							applyTitlebarTheme(w.hwnd, t)
						}
					}
				}
				rt.fireSystem(window.RuntimeThemeChanged)
			}
		case wmPowerBroadcast:
			switch wParam {
			case pbtApmSuspend:
				rt.fireSystem(window.RuntimeSuspend)
			case pbtApmResumeAutomatic, pbtApmResumeSuspend:
				rt.fireSystem(window.RuntimeResume)
			}
			return 1 // TRUE: processed
		case wmCommand:
			if w := rt.manager.byHandle(h); w != nil && w.fireMenuCommand(wParam) {
				return 0
			}
		case wmDropFiles:
			if w := rt.manager.byHandle(h); w != nil {
				w.handleDrop(wParam)
			}
			return 0
		case wmClose:
			if w := rt.manager.byHandle(h); w != nil {
				if w.hideOnCloseEnabled() {
					procShowWindow.Call(hwnd, swHide)
					return 0
				}
				if w.fireClose() { // an EventClose handler called PreventDefault
					return 0 // returning 0 from WM_CLOSE cancels the close
				}
			}
			procDestroyWindow.Call(hwnd)
			return 0
		case wmDestroy:
			if w := rt.manager.byHandle(h); w != nil {
				w.dispose()
			}
			if rt.manager.remove(h) == 0 {
				procPostQuitMessage.Call(0)
			}
			return 0
		}
	}
	ret, _, _ := procDefWindowProcW.Call(hwnd, message, wParam, lParam)
	return ret
}

type runtime struct {
	cfg     window.RuntimeConfig
	manager *manager

	mu      sync.Mutex
	tasks   []func()
	events  map[window.RuntimeEvent][]func()
	schemes map[string]webview.SchemeHandler
	msgHWND windows.Handle
	lastSys map[window.RuntimeEvent]time.Time // fireSystem dedupe (per-window broadcasts)
	hotkeys map[uintptr]func()
}

func (r *runtime) Run() error {
	goruntime.LockOSThread()
	enableDPIAwareness() // before any window: otherwise Windows blurs us via DPI virtualization
	coInitSTA()          // WebView2 requires an STA UI thread

	activeMu.Lock()
	activeRT = r
	activeMu.Unlock()

	hwnd, err := createWindow(window.Options{}, true) // message-only window for Dispatch wakeups
	if err != nil {
		return err
	}
	r.mu.Lock()
	r.msgHWND = hwnd
	r.mu.Unlock()

	r.fire(window.RuntimeReady)

	var m tagMSG
	for {
		ret, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		switch int32(ret) {
		case -1:
			return fmt.Errorf("GetMessage failed")
		case 0:
			return nil // WM_QUIT
		default:
			if r.translateAccelerator(&m) {
				continue
			}
			procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
			procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
		}
	}
}

func (r *runtime) Quit() {
	r.fire(window.RuntimeBeforeQuit)
	r.Dispatch(func() { procPostQuitMessage.Call(0) })
}

func (r *runtime) Dispatch(fn func()) {
	r.mu.Lock()
	r.tasks = append(r.tasks, fn)
	hwnd := r.msgHWND
	r.mu.Unlock()
	if hwnd != 0 {
		procPostMessageW.Call(uintptr(hwnd), uintptr(wmApp), 0, 0)
	}
}

func (r *runtime) drainTasks() {
	r.mu.Lock()
	tasks := r.tasks
	r.tasks = nil
	r.mu.Unlock()
	for _, fn := range tasks {
		fn()
	}
}

func (r *runtime) Windows() window.Manager { return r.manager }

func (r *runtime) RegisterScheme(scheme string, h webview.SchemeHandler) {
	r.mu.Lock()
	r.schemes[scheme] = h
	r.mu.Unlock()
}

func (r *runtime) On(evt window.RuntimeEvent, fn func()) {
	r.mu.Lock()
	r.events[evt] = append(r.events[evt], fn)
	r.mu.Unlock()
}

func (r *runtime) fireSystem(evt window.RuntimeEvent) {
	now := time.Now()
	r.mu.Lock()
	if r.lastSys == nil {
		r.lastSys = map[window.RuntimeEvent]time.Time{}
	}
	if last, ok := r.lastSys[evt]; ok && now.Sub(last) < 200*time.Millisecond {
		r.mu.Unlock()
		return
	}
	r.lastSys[evt] = now
	r.mu.Unlock()
	r.fire(evt)
}

func (r *runtime) fire(evt window.RuntimeEvent) {
	r.mu.Lock()
	fns := append([]func(){}, r.events[evt]...)
	r.mu.Unlock()
	for _, fn := range fns {
		fn()
	}
}

type manager struct {
	rt     *runtime
	mu     sync.Mutex
	byID   map[window.ID]*win
	byHWND map[windows.Handle]*win
	seq    int
}

func (m *manager) New(opts window.Options) (window.Window, error) {
	hwnd, err := createWindow(opts, false)
	if err != nil {
		return nil, err
	}
	w := &win{
		hwnd:        hwnd,
		opts:        opts,
		hideOnClose: opts.HideOnClose,
		rt:          m.rt,
		view:        newView(m.rt.Dispatch, m.rt.cfg.OpenExternal),
		events:      map[window.Event][]func(window.EventData){},
	}
	if opts.FileDrop {
		procDragAcceptFiles.Call(uintptr(hwnd), 1)
	}
	if opts.InitScript != "" {
		w.view.InitScript(opts.InitScript)
	}
	if opts.URL != "" {
		w.view.startURL = opts.URL
		w.view.guard.Trust(opts.URL)
	}

	m.mu.Lock()
	m.seq++
	id := opts.ID
	if id == "" {
		id = window.ID(fmt.Sprintf("win-%d", m.seq))
	}
	w.id = id
	m.byID[id] = w
	m.byHWND[hwnd] = w
	m.mu.Unlock()

	if opts.Width > 0 && opts.Height > 0 {
		w.SetSize(opts.Width, opts.Height)
	}
	switch {
	case opts.Center:
		w.Center()
	case opts.X != nil || opts.Y != nil:
		// Keep whichever axis the caller left unset at the OS default position.
		x, y := w.Position()
		if opts.X != nil {
			x = *opts.X
		}
		if opts.Y != nil {
			y = *opts.Y
		}
		w.SetPosition(x, y)
	}

	// Bring up the WebView2 control asynchronously; the callbacks run on the UI
	// thread (this thread, once the message loop is pumping). A failure here
	// leaves a usable blank native window.
	if err := w.startAttach(m.rt.cfg.Identifier); err != nil {
		return w, fmt.Errorf("webview2 attach: %w", err)
	}
	return w, nil
}

func (m *manager) Get(id window.ID) (window.Window, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, ok := m.byID[id]
	return w, ok
}

func (m *manager) All() []window.Window {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]window.Window, 0, len(m.byID))
	for _, w := range m.byID {
		out = append(out, w)
	}
	return out
}

func (m *manager) Count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.byID)
}

func (m *manager) byHandle(hwnd windows.Handle) *win {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.byHWND[hwnd]
}

func (m *manager) remove(hwnd windows.Handle) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	if w, ok := m.byHWND[hwnd]; ok {
		delete(m.byHWND, hwnd)
		delete(m.byID, w.id)
	}
	return len(m.byHWND)
}

type win struct {
	mu          sync.Mutex
	id          window.ID
	hwnd        windows.Handle
	opts        window.Options
	state       window.State
	hideOnClose bool
	rt          *runtime
	view        *webview2View
	controller  unsafe.Pointer // ICoreWebView2Controller (set async)
	core        unsafe.Pointer // ICoreWebView2 (set async)
	env         unsafe.Pointer // ICoreWebView2Environment (set async)
	events      map[window.Event][]func(window.EventData)
	handlers    handlerSet // per-window COM callbacks, unpinned on dispose
	envKeep     []any      // env-options objects pinned in handlerKeep, unpinned on dispose
	closeFired  bool       // EventClose already fired (WM_CLOSE path); dispose won't re-fire
	menu        menuState  // bar + accelerator table + command ids, replaced whole by SetMenuBar

	fullscreen bool    // currently borderless-fullscreen
	fsStyle    uintptr // windowed GWL_STYLE, restored on exit
	fsRect     tagRECT // windowed rect, restored on exit
}

func (w *win) ID() window.ID      { return w.id }
func (w *win) View() webview.View { return w.view }

// startAttach kicks off the async WebView2 bring-up. onCore runs on the UI
// thread and wires bounds, the JS->Go message channel and the initial nav.
func (w *win) startAttach(identifier string) error {
	// Collect registered scheme names to register as custom schemes at env
	// creation (must happen before navigation to scorix://...).
	var schemeNames []string
	if w.rt != nil {
		w.rt.mu.Lock()
		for k := range w.rt.schemes {
			schemeNames = append(schemeNames, k)
		}
		w.rt.mu.Unlock()
	}
	// A writable, per-user userDataFolder is REQUIRED: passing "" makes WebView2
	// default to "<exe>.WebView2" next to the executable, which is unwritable when
	// the app is installed under C:\Program Files - env creation then fails and the
	// window never loads (the app looks like it "won't open"). See
	// webviewUserDataFolder. w.handlers.add tracks the env/controller completion
	// handlers so they're unpinned when the window is disposed.
	keepEnv := func(objs []any) { w.mu.Lock(); w.envKeep = objs; w.mu.Unlock() }
	return createEnvironment(w.hwnd, webviewUserDataFolder(identifier), schemeNames, w.handlers.add, keepEnv, func(core, controller, env unsafe.Pointer) {
		// controller/env are borrowed here; AddRef to retain them or WebView2
		// releases them and our stored pointers dangle (crash on next use, e.g.
		// WM_SIZE -> PutBounds). `core` is NOT AddRef'd: it came from
		// get_CoreWebView2 (comCallOut), an [out,retval] getter that already returns
		// an owned ref - dispose()'s single Release balances it. (AddRef'ing here too
		// was a +1 leak per window. NEEDS Windows runtime validation.)
		comCall(controller, iunknownAddRef)
		comCall(env, iunknownAddRef)

		w.mu.Lock()
		w.core, w.controller, w.env = core, controller, env
		w.mu.Unlock()

		comCall(controller, ctrlPutIsVisible, 1)

		if w.opts.FileDrop {
			if c4, hr := comCallOut(controller, iunknownQueryInterface, uintptr(unsafe.Pointer(&iidController4))); hr == 0 && c4 != nil { // webview keeps eating OLE drops otherwise; WM_DROPFILES never arrives
				comCall(c4, ctrl4PutAllowExternalDrop, 0)
				comCall(c4, iunknownRelease)
			}
		}

		if settings, hr := comCallOut(core, cwvGetSettings); hr == 0 && settings != nil {
			enable := uintptr(0)
			if w.opts.DevTools {
				enable = 1
			}
			comCall(settings, settingsPutAreDevToolsEnabled, enable)
			comCall(settings, iunknownRelease)
		}

		w.updateBounds()

		// Wire any registered custom-scheme handlers (in-process asset serving).
		if w.rt != nil {
			w.rt.mu.Lock()
			schemes := make(map[string]webview.SchemeHandler, len(w.rt.schemes))
			for k, v := range w.rt.schemes {
				schemes[k] = v
			}
			w.rt.mu.Unlock()
			for scheme, h := range schemes {
				w.handlers.add(wireScheme(core, env, scheme, h))
			}
		}

		msgHandler := w.handlers.add(newHandler(func(_ /*sender*/, args unsafe.Pointer) {
			var source string
			if src, _ := comCallOut(args, argsGetSource); src != nil {
				source = windows.UTF16PtrToString((*uint16)(src))
				coTaskMemFree(src)
			}
			p, _ := comCallOut(args, argsTryGetWebMessageAsString)
			if p != nil {
				s := windows.UTF16PtrToString((*uint16)(p))
				coTaskMemFree(p)
				w.view.deliver(source, []byte(s))
			}
		}))
		token := new(int64) // heap: GC-stable address for the out-param
		comCall(core, cwvAddWebMessageReceived, uintptr(unsafe.Pointer(msgHandler)), uintptr(unsafe.Pointer(token)))

		// Auto-grant microphone: WebView2 denies it by default and never
		// prompts, so in-page getUserMedia({audio}) rejects silently without
		// this handler. Only microphone is allowed; other kinds fall through
		// to the default deny.
		permHandler := w.handlers.add(newHandler(func(_ /*sender*/, args unsafe.Pointer) {
			if args == nil {
				return
			}
			kind := new(int32) // heap: GC-stable out-param
			comCall(args, permArgsGetPermissionKind, uintptr(unsafe.Pointer(kind)))
			if *kind == permKindMicrophone {
				// Don't touch a Handled property: it's not on the base
				// PermissionRequestedEventArgs vtable (only on ...EventArgs2),
				// so calling that slot overruns the vtable and crashes.
				comCall(args, permArgsPutPermissionState, uintptr(permStateAllow))
			}
		}))
		permToken := new(int64)
		comCall(core, cwvAddPermissionRequested, uintptr(unsafe.Pointer(permHandler)), uintptr(unsafe.Pointer(permToken)))

		navHandler := w.handlers.add(newHandler(func(_, args unsafe.Pointer) {
			if args == nil {
				return
			}
			uri := argString(args, navArgsGetURI)
			if !w.view.guard.KeepsOut(uri) {
				return
			}
			comCall(args, navArgsPutCancel, 1)
			w.view.keepOut(uri, argBool(args, navArgsGetUserInitiated))
		}))
		navToken := new(int64)
		comCall(core, cwvAddNavigationStarting, uintptr(unsafe.Pointer(navHandler)), uintptr(unsafe.Pointer(navToken)))

		newWinHandler := w.handlers.add(newHandler(func(_, args unsafe.Pointer) {
			if args == nil {
				return
			}
			comCall(args, newWinArgsPutHandled, 1)
			if uri := argString(args, newWinArgsGetURI); w.view.guard.KeepsOut(uri) {
				w.view.keepOut(uri, argBool(args, newWinArgsGetUserInit))
			}
		}))
		newWinToken := new(int64)
		comCall(core, cwvAddNewWindowRequested, uintptr(unsafe.Pointer(newWinHandler)), uintptr(unsafe.Pointer(newWinToken)))

		w.view.ready(core)
	})
}

func (w *win) handleDrop(hDrop uintptr) {
	const fromEnd = 0xFFFFFFFF
	count, _, _ := procDragQueryFileW.Call(hDrop, fromEnd, 0, 0)
	files := make([]string, 0, count)
	buf := make([]uint16, 4096)
	for i := uintptr(0); i < count; i++ {
		n, _, _ := procDragQueryFileW.Call(hDrop, i, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
		if n > 0 {
			files = append(files, windows.UTF16ToString(buf[:n]))
		}
	}
	var pt tagPOINT
	procDragQueryPoint.Call(hDrop, uintptr(unsafe.Pointer(&pt)))
	procDragFinish.Call(hDrop)
	if len(files) == 0 {
		return
	}
	dpi := w.windowDPI()
	w.mu.Lock()
	fns := append([]func(window.EventData){}, w.events[window.EventFileDrop]...)
	id := w.id
	w.mu.Unlock()
	data := window.EventData{Window: id, X: toLogical(int(pt.x), dpi), Y: toLogical(int(pt.y), dpi), Files: files}
	winevent.Fire(window.EventFileDrop, fns, data)
}

func (w *win) updateBounds() {
	w.mu.Lock()
	controller := w.controller
	w.mu.Unlock()
	if controller == nil {
		return
	}
	var r tagRECT
	procGetClientRect.Call(uintptr(w.hwnd), uintptr(unsafe.Pointer(&r)))
	comCall(controller, ctrlPutBounds, uintptr(unsafe.Pointer(&r)))
}

// Locked: IPC goroutines write the theme while wndProc reads it on the UI thread.
func (w *win) SetTheme(theme string) {
	w.mu.Lock()
	w.opts.Theme = theme
	w.mu.Unlock()
	applyTitlebarTheme(w.hwnd, theme)
}

func (w *win) theme() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.opts.Theme
}

func (w *win) SetTitle(title string) {
	procSetWindowTextW.Call(uintptr(w.hwnd), uintptr(unsafe.Pointer(mustUTF16(title))))
}

func (w *win) SetSize(cw, ch int) {
	cw, ch = clampSize(cw, ch, w.opts.MinWidth, w.opts.MinHeight, w.opts.MaxWidth, w.opts.MaxHeight)
	dpi := w.windowDPI()
	procSetWindowPos.Call(uintptr(w.hwnd), 0, 0, 0,
		uintptr(toPhysical(cw, dpi)), uintptr(toPhysical(ch, dpi)), swpNoMove|swpNoZOrder|swpNoActivate)
}

// physSize is the outer window size in physical pixels.
func (w *win) physSize() (int, int) {
	var r tagRECT
	procGetWindowRect.Call(uintptr(w.hwnd), uintptr(unsafe.Pointer(&r)))
	return int(r.right - r.left), int(r.bottom - r.top)
}

func (w *win) Size() (int, int) {
	pw, ph := w.physSize()
	dpi := w.windowDPI()
	return toLogical(pw, dpi), toLogical(ph, dpi)
}

func (w *win) SetPosition(x, y int) {
	dpi := w.windowDPI()
	procSetWindowPos.Call(uintptr(w.hwnd), 0,
		uintptr(toPhysical(x, dpi)), uintptr(toPhysical(y, dpi)), 0, 0, swpNoSize|swpNoZOrder|swpNoActivate)
}

func (w *win) Position() (int, int) {
	var r tagRECT
	procGetWindowRect.Call(uintptr(w.hwnd), uintptr(unsafe.Pointer(&r)))
	dpi := w.windowDPI()
	return toLogical(int(r.left), dpi), toLogical(int(r.top), dpi)
}

func (w *win) SetMinSize(a, b int) {
	w.mu.Lock()
	w.opts.MinWidth, w.opts.MinHeight = a, b
	w.mu.Unlock()
}

func (w *win) SetMaxSize(a, b int) {
	w.mu.Lock()
	w.opts.MaxWidth, w.opts.MaxHeight = a, b
	w.mu.Unlock()
}

func (w *win) applyMinMax(lParam uintptr) bool {
	w.mu.Lock()
	minW, minH := w.opts.MinWidth, w.opts.MinHeight
	maxW, maxH := w.opts.MaxWidth, w.opts.MaxHeight
	fs := w.fullscreen
	w.mu.Unlock()
	if fs || (minW <= 0 && minH <= 0 && maxW <= 0 && maxH <= 0) {
		return false
	}
	dpi := w.windowDPI() // MINMAXINFO track sizes are physical pixels
	mmi := (*tagMINMAXINFO)(unsafe.Pointer(lParam))
	if minW > 0 {
		mmi.ptMinTrackSize.x = int32(toPhysical(minW, dpi))
	}
	if minH > 0 {
		mmi.ptMinTrackSize.y = int32(toPhysical(minH, dpi))
	}
	if maxW > 0 {
		mmi.ptMaxTrackSize.x = int32(toPhysical(maxW, dpi))
	}
	if maxH > 0 {
		mmi.ptMaxTrackSize.y = int32(toPhysical(maxH, dpi))
	}
	return true
}

func (w *win) Center() {
	cw, ch := w.physSize() // physical px throughout: work area, size and SetWindowPos all match
	wr := monitorWorkRect(w.hwnd)
	x, y := centerPosition(cw, ch, int(wr.right-wr.left), int(wr.bottom-wr.top))
	procSetWindowPos.Call(uintptr(w.hwnd), 0,
		uintptr(int(wr.left)+x), uintptr(int(wr.top)+y), 0, 0, swpNoSize|swpNoZOrder|swpNoActivate)
}

func (w *win) Show() {
	procShowWindow.Call(uintptr(w.hwnd), swShowNormal)
	// A process's FIRST ShowWindow ignores nCmdShow and obeys the launcher's
	// STARTUPINFO.wShowWindow instead (Win32 contract). Any parent that spawns
	// us with SW_HIDE therefore eats the one call that puts the app on screen:
	// the window is created at the right size, no API fails, no log line is
	// written, and nothing appears. `scorix dev` hits this every time, because
	// it supervises the app through proc, which sets HideWindow to keep the
	// console-subsystem dev binary from opening a console. Show() is an
	// explicit request from the app - the launcher does not get a vote.
	if visible, _, _ := procIsWindowVisible.Call(uintptr(w.hwnd)); visible == 0 {
		procShowWindow.Call(uintptr(w.hwnd), swShowNormal)
	}
	procSetForegroundWin.Call(uintptr(w.hwnd))
}
func (w *win) Hide()       { procShowWindow.Call(uintptr(w.hwnd), swHide) }
func (w *win) Focus()      { procSetForegroundWin.Call(uintptr(w.hwnd)) }
func (w *win) Minimize()   { procShowWindow.Call(uintptr(w.hwnd), swMinimize) }
func (w *win) Maximize()   { procShowWindow.Call(uintptr(w.hwnd), swMaximize) }
func (w *win) Unmaximize() { procShowWindow.Call(uintptr(w.hwnd), swRestore) }
func (w *win) Restore()    { procShowWindow.Call(uintptr(w.hwnd), swRestore) }

func (w *win) StartDrag() {
	procReleaseCapture.Call() // best-effort; the webview may hold capture
	procPostMessageW.Call(uintptr(w.hwnd), uintptr(wmNCLButtonDown), htCaption, 0)
}

// IsFullscreen is authoritative here: borderless-fullscreen is entirely our own
// style swap, so nothing outside this driver can enter or leave it.
func (w *win) IsFullscreen() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.fullscreen
}

func (w *win) SetFullscreen(on bool) {
	// Approximation via maximize; true borderless-fullscreen (style swap +
	// monitor rect).
	w.mu.Lock()
	if on == w.fullscreen {
		w.mu.Unlock()
		return
	}
	if on {
		style, _, _ := procGetWindowLongPtr.Call(uintptr(w.hwnd), gwlStyle)
		w.fsStyle = style
		procGetWindowRect.Call(uintptr(w.hwnd), uintptr(unsafe.Pointer(&w.fsRect)))
		w.fullscreen = true
		w.mu.Unlock()
		// Strip the caption/border, then cover the monitor.
		procSetWindowLongPtr.Call(uintptr(w.hwnd), gwlStyle, style&^wsOverlappedWindow)
		mr := monitorRect(w.hwnd)
		procSetWindowPos.Call(uintptr(w.hwnd), 0, uintptr(mr.left), uintptr(mr.top),
			uintptr(mr.right-mr.left), uintptr(mr.bottom-mr.top), swpNoZOrder|swpFrameChanged)
		return
	}
	style, r := w.fsStyle, w.fsRect
	w.fullscreen = false
	w.mu.Unlock()
	procSetWindowLongPtr.Call(uintptr(w.hwnd), gwlStyle, style)
	procSetWindowPos.Call(uintptr(w.hwnd), 0, uintptr(r.left), uintptr(r.top),
		uintptr(r.right-r.left), uintptr(r.bottom-r.top), swpNoZOrder|swpFrameChanged)
}

// monitorRect returns the full bounds of the monitor the window is on.
func monitorRect(hwnd windows.Handle) tagRECT {
	return monitorInfoFor(hwnd).rcMonitor
}

// monitorWorkRect returns the work area (full bounds minus taskbar) of the
// window's monitor - the region to center within.
func monitorWorkRect(hwnd windows.Handle) tagRECT {
	return monitorInfoFor(hwnd).rcWork
}

func monitorInfoFor(hwnd windows.Handle) monitorInfo {
	hmon, _, _ := procMonitorFromWin.Call(uintptr(hwnd), monitorToNearest)
	mi := monitorInfo{}
	mi.cbSize = uint32(unsafe.Sizeof(mi))
	procGetMonitorInfoW.Call(hmon, uintptr(unsafe.Pointer(&mi)))
	return mi
}

func (w *win) SetAlwaysOnTop(on bool) {
	after := hwndNoTopmost
	if on {
		after = hwndTopmost
	}
	procSetWindowPos.Call(uintptr(w.hwnd), after, 0, 0, 0, 0, swpNoMove|swpNoSize)
}

// Read off the window: another app demoting us clears WS_EX_TOPMOST.
func (w *win) IsAlwaysOnTop() bool {
	ex, _, _ := procGetWindowLongPtr.Call(uintptr(w.hwnd), gwlExStyle)
	return ex&wsExTopmost != 0
}

func (w *win) IsVisible() bool {
	r, _, _ := procIsWindowVisible.Call(uintptr(w.hwnd))
	return r != 0
}

func (w *win) State() window.State {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.state
}

// Close destroys the window via the runtime dispatch, since DestroyWindow must
// run on the creating (UI) thread.
//
// Close destroys the window. Programmatic close goes straight to WM_DESTROY
// (bypassing WM_CLOSE/hideOnClose/PreventDefault - code that calls Close means
// it); dispose() fires EventClose on that path so app teardown still runs.
func (w *win) Close() {
	hwnd := w.hwnd
	if w.rt != nil {
		w.rt.Dispatch(func() { procDestroyWindow.Call(uintptr(hwnd)) })
		return
	}
	procDestroyWindow.Call(uintptr(hwnd))
}

// dispose closes the controller and releases the COM objects AddRef'd in
// startAttach (controller/core/env). Called on WM_DESTROY. Idempotent.
func (w *win) dispose() {
	w.mu.Lock()
	fireClose := !w.closeFired // WM_CLOSE already fired it on a user close
	w.closeFired = true
	core, controller, env := w.core, w.controller, w.env
	w.core, w.controller, w.env = nil, nil, nil
	envKeep := w.envKeep
	w.envKeep = nil
	w.mu.Unlock()
	// On a programmatic Close (no WM_CLOSE), fire EventClose here so the app's
	// per-window teardown (removeSender, bridge removal, winClose drain) runs.
	if fireClose {
		w.fire(window.EventClose)
	}
	if controller != nil {
		comCall(controller, ctrlClose)
		comCall(controller, iunknownRelease)
	}
	if core != nil {
		comCall(core, iunknownRelease)
	}
	if env != nil {
		comCall(env, iunknownRelease)
	}
	// WebView2 has released its refs; now unpin our per-window callbacks AND the
	// env-options graph so they (and the *win they capture) can be collected.
	w.handlers.release()
	w.releaseMenu()
	for _, o := range envKeep {
		handlerKeep.Delete(o)
	}
}
func (w *win) SetHideOnClose(on bool) { w.mu.Lock(); w.hideOnClose = on; w.mu.Unlock() }

func (w *win) hideOnCloseEnabled() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.hideOnClose
}

func (w *win) On(evt window.Event, fn func(window.EventData)) {
	w.mu.Lock()
	w.events[evt] = append(w.events[evt], fn)
	w.mu.Unlock()
}

func (w *win) handleSize(kind uintptr) {
	w.mu.Lock()
	switch kind {
	case sizeMinimized:
		w.state = window.StateMinimized
	case sizeMaximized:
		w.state = window.StateMaximized
	default:
		w.state = window.StateNormal
	}
	w.mu.Unlock()

	w.updateBounds() // keep the WebView2 control filling the client area

	switch kind {
	case sizeMinimized:
		w.fire(window.EventMinimize)
	case sizeMaximized:
		w.fire(window.EventMaximize)
	default:
		w.fire(window.EventResize)
	}
}

func (w *win) fire(evt window.Event) {
	w.mu.Lock()
	fns := append([]func(window.EventData){}, w.events[evt]...)
	id := w.id
	w.mu.Unlock()
	winevent.Fire(evt, fns, window.EventData{Window: id})
}

// fireClose dispatches EventClose and reports whether a handler vetoed via
// PreventDefault. Handlers run synchronously on the UI thread, so `prevented`
// needs no synchronization.
func (w *win) fireClose() (prevented bool) {
	w.mu.Lock()
	fns := append([]func(window.EventData){}, w.events[window.EventClose]...)
	id := w.id
	w.mu.Unlock()
	data := window.EventData{Window: id, PreventDefault: func() { prevented = true }}
	winevent.Fire(window.EventClose, fns, data)
	if !prevented { // close proceeds to WM_DESTROY; dispose must not re-fire EventClose
		w.mu.Lock()
		w.closeFired = true
		w.mu.Unlock()
	}
	return prevented
}
