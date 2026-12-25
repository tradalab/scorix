// Package headless is a window.Driver with no native window, for web mode and tests.
package headless

import (
	"context"
	"errors"
	"strconv"
	"sync"

	"github.com/tradalab/scorix/internal/winevent"
	"github.com/tradalab/scorix/webview"
	"github.com/tradalab/scorix/window"
)

var (
	_ window.Driver  = driver{}
	_ window.Runtime = (*runtime)(nil)
	_ window.Manager = (*manager)(nil)
	_ window.Window  = (*win)(nil)
	_ webview.View   = (*view)(nil)

	_ window.MenuBarSetter      = (*win)(nil)
	_ window.ContextMenuPopper  = (*win)(nil)
	_ window.EditCommander      = (*win)(nil)
	_ window.FullscreenReporter = (*win)(nil)
)

func New() window.Driver { return driver{} }

type driver struct{}

func (driver) Name() string { return "headless" }

func (driver) NewRuntime(cfg window.RuntimeConfig) (window.Runtime, error) {
	return &runtime{
		manager: &manager{windows: map[window.ID]*win{}},
		quit:    make(chan struct{}),
		tasks:   make(chan func(), 64),
		events:  map[window.RuntimeEvent][]func(){},
		schemes: map[string]webview.SchemeHandler{},
	}, nil
}

type runtime struct {
	manager *manager

	quit   chan struct{}
	tasks  chan func()
	closed bool

	mu      sync.Mutex
	events  map[window.RuntimeEvent][]func()
	schemes map[string]webview.SchemeHandler
}

func (r *runtime) Run() error {
	r.fire(window.RuntimeReady)
	for {
		select {
		case fn := <-r.tasks:
			fn()
		case <-r.quit:
			return nil
		}
	}
}

func (r *runtime) Quit() {
	r.fire(window.RuntimeBeforeQuit)
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.closed {
		r.closed = true
		close(r.quit)
	}
}

func (r *runtime) Dispatch(fn func()) {
	select {
	case r.tasks <- fn:
	case <-r.quit:
	}
}

func (r *runtime) Windows() window.Manager { return r.manager }

func (r *runtime) Screens() []window.Screen {
	// A fixture, not enumeration: headless has no display to query. Real
	// monitors (any count/size/DPI) come from the webview2 driver; web mode
	// returns nil because the screen belongs to the browser client.
	return []window.Screen{{W: 1920, H: 1080, Primary: true, Scale: 1}}
}

func (r *runtime) RegisterScheme(scheme string, h webview.SchemeHandler) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.schemes[scheme] = h
}

func (r *runtime) On(evt window.RuntimeEvent, fn func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events[evt] = append(r.events[evt], fn)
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
	mu      sync.Mutex
	windows map[window.ID]*win
	seq     int
}

func (m *manager) New(opts window.Options) (window.Window, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := opts.ID
	if id == "" {
		m.seq++
		id = window.ID("win-" + strconv.Itoa(m.seq))
	}
	w := &win{
		id:      id,
		opts:    opts,
		w:       opts.Width,
		h:       opts.Height,
		visible: true,
		view:    &view{},
		events:  map[window.Event][]func(window.EventData){},
	}
	m.windows[id] = w
	return w, nil
}

func DropFiles(w window.Window, x, y int, paths ...string) {
	hw, ok := w.(*win)
	if !ok {
		return
	}
	hw.mu.Lock()
	fns := append([]func(window.EventData){}, hw.events[window.EventFileDrop]...)
	id := hw.id
	hw.mu.Unlock()
	data := window.EventData{Window: id, X: x, Y: y, Files: paths}
	winevent.Fire(window.EventFileDrop, fns, data)
}

// Fire lets tests simulate driver-originated runtime events.
func Fire(rt window.Runtime, evt window.RuntimeEvent) {
	if r, ok := rt.(*runtime); ok {
		r.fire(evt)
	}
}

func OptionsOf(w window.Window) window.Options {
	if hw, ok := w.(*win); ok {
		return hw.opts
	}
	return window.Options{}
}

func (m *manager) Get(id window.ID) (window.Window, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, ok := m.windows[id]
	return w, ok
}

func (m *manager) All() []window.Window {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]window.Window, 0, len(m.windows))
	for _, w := range m.windows {
		out = append(out, w)
	}
	return out
}

func (m *manager) Count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.windows)
}

type win struct {
	mu      sync.Mutex
	id      window.ID
	opts    window.Options // creation options, for OptionsOf assertions
	w, h    int
	x, y    int
	state   window.State
	visible bool
	drags   int
	menu    []window.MenuItem
	popups  [][]window.MenuItem
	edits   []window.EditCommand
	closed  bool
	view    *view
	events  map[window.Event][]func(window.EventData)
}

func (w *win) Closed() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.closed
}

func (w *win) ID() window.ID      { return w.id }
func (w *win) View() webview.View { return w.view }

func (w *win) SetTitle(string) {}

func (w *win) SetSize(a, b int) {
	w.mu.Lock()
	w.w, w.h = a, b
	w.mu.Unlock()
	w.fire(window.EventResize)
}

func (w *win) Size() (int, int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.w, w.h
}

func (w *win) SetPosition(a, b int) {
	w.mu.Lock()
	w.x, w.y = a, b
	w.mu.Unlock()
	w.fire(window.EventMove)
}

func (w *win) Position() (int, int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.x, w.y
}

func (w *win) SetMinSize(int, int) {}
func (w *win) SetMaxSize(int, int) {}
func (w *win) Center()             {}

func (w *win) Show() {
	w.mu.Lock()
	w.visible = true
	w.mu.Unlock()
	w.fire(window.EventFocus)
}

func (w *win) Hide() {
	w.mu.Lock()
	w.visible = false
	w.mu.Unlock()
	w.fire(window.EventBlur)
}

func (w *win) Focus()      { w.fire(window.EventFocus) }
func (w *win) Minimize()   { w.setState(window.StateMinimized, window.EventMinimize) }
func (w *win) Maximize()   { w.setState(window.StateMaximized, window.EventMaximize) }
func (w *win) Unmaximize() { w.setState(window.StateNormal, window.EventResize) }
func (w *win) Restore()    { w.setState(window.StateNormal, window.EventResize) }

func (w *win) SetFullscreen(on bool) {
	if on {
		w.setState(window.StateFullscreen, window.EventResize)
		return
	}
	w.setState(window.StateNormal, window.EventResize)
}

func (w *win) IsFullscreen() bool { return w.State() == window.StateFullscreen }

func (w *win) SetAlwaysOnTop(bool) {}

func (w *win) StartDrag() {
	w.mu.Lock()
	w.drags++
	w.mu.Unlock()
}

func DragCount(w window.Window) int {
	if hw, ok := w.(*win); ok {
		hw.mu.Lock()
		defer hw.mu.Unlock()
		return hw.drags
	}
	return 0
}

func (w *win) IsVisible() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.visible
}

func (w *win) State() window.State {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.state
}

func (w *win) Close() {
	w.mu.Lock()
	fns := append([]func(window.EventData){}, w.events[window.EventClose]...)
	data := window.EventData{Window: w.id, W: w.w, H: w.h, X: w.x, Y: w.y}
	w.mu.Unlock()
	prevented := false
	data.PreventDefault = func() { prevented = true }
	winevent.Fire(window.EventClose, fns, data)
	if prevented {
		return
	}
	w.mu.Lock()
	w.closed = true
	w.mu.Unlock()
}
func (w *win) SetHideOnClose(bool) {}

func (w *win) On(evt window.Event, fn func(window.EventData)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.events[evt] = append(w.events[evt], fn)
}

func (w *win) setState(s window.State, evt window.Event) {
	w.mu.Lock()
	w.state = s
	w.mu.Unlock()
	w.fire(evt)
}

func (w *win) fire(evt window.Event) {
	w.mu.Lock()
	fns := append([]func(window.EventData){}, w.events[evt]...)
	data := window.EventData{Window: w.id, W: w.w, H: w.h, X: w.x, Y: w.y}
	w.mu.Unlock()
	winevent.Fire(evt, fns, data)
}

type view struct {
	mu     sync.Mutex
	onMsg  func(raw []byte)
	toJS   [][]byte
	png    []byte
	capErr error
}

func (v *view) Capture(context.Context) ([]byte, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.capErr != nil {
		return nil, v.capErr
	}
	if v.png == nil {
		return nil, errors.New("headless: nothing drawn yet")
	}
	return append([]byte(nil), v.png...), nil
}

// SetCapture is what the next Capture on w returns.
func SetCapture(w window.Window, png []byte, err error) {
	v := w.View().(*view)
	v.mu.Lock()
	v.png, v.capErr = append([]byte(nil), png...), err
	v.mu.Unlock()
}

func (v *view) Navigate(string)   {}
func (v *view) LoadHTML(string)   {}
func (v *view) InitScript(string) {}
func (v *view) Eval(string)       {}
func (v *view) OpenDevTools()     {}

func (v *view) OnMessage(fn func(raw []byte)) {
	v.mu.Lock()
	v.onMsg = fn
	v.mu.Unlock()
}

func (v *view) PostMessage(raw []byte) error {
	v.mu.Lock()
	v.toJS = append(v.toJS, append([]byte(nil), raw...))
	v.mu.Unlock()
	return nil
}

// Inject simulates a JS -> Go message on a window's view.
func Inject(w window.Window, raw []byte) {
	if v, ok := w.View().(*view); ok {
		v.mu.Lock()
		fn := v.onMsg
		v.mu.Unlock()
		if fn != nil {
			fn(raw)
		}
	}
}

// Sent returns the Go -> JS messages pushed to a window's view, for assertions.
func Sent(w window.Window) [][]byte {
	if v, ok := w.View().(*view); ok {
		v.mu.Lock()
		defer v.mu.Unlock()
		return append([][]byte{}, v.toJS...)
	}
	return nil
}

func (w *win) SetMenuBar(items []window.MenuItem) {
	w.mu.Lock()
	w.menu = items
	w.mu.Unlock()
}

func (w *win) PopupMenu(items []window.MenuItem, _, _ int) {
	w.mu.Lock()
	w.popups = append(w.popups, items)
	w.mu.Unlock()
}

func (w *win) EditCommand(cmd window.EditCommand) {
	w.mu.Lock()
	w.edits = append(w.edits, cmd)
	w.mu.Unlock()
}

func MenuOf(w window.Window) []window.MenuItem {
	if hw, ok := w.(*win); ok {
		hw.mu.Lock()
		defer hw.mu.Unlock()
		return hw.menu
	}
	return nil
}

func Popups(w window.Window) [][]window.MenuItem {
	if hw, ok := w.(*win); ok {
		hw.mu.Lock()
		defer hw.mu.Unlock()
		return append([][]window.MenuItem{}, hw.popups...)
	}
	return nil
}

func EditCommands(w window.Window) []window.EditCommand {
	if hw, ok := w.(*win); ok {
		hw.mu.Lock()
		defer hw.mu.Unlock()
		return append([]window.EditCommand{}, hw.edits...)
	}
	return nil
}

// ClickMenu activates the first bar item with that label, searching submenus.
func ClickMenu(w window.Window, label string) bool { return clickItem(MenuOf(w), label) }

// ClickPopup activates an item of the most recent popup.
func ClickPopup(w window.Window, label string) bool {
	p := Popups(w)
	if len(p) == 0 {
		return false
	}
	return clickItem(p[len(p)-1], label)
}

func clickItem(items []window.MenuItem, label string) bool {
	for _, it := range items {
		if it.Label == label && it.OnClick != nil {
			it.OnClick()
			return true
		}
		if clickItem(it.Submenu, label) {
			return true
		}
	}
	return false
}
