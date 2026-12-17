package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	ipc "github.com/tradalab/scorix/internal/ipc"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/window"
)

const mainWindowName = "main"

type AppWindow struct {
	window.Window
	Client ClientID // targeted-emit id for this window's frontend

	app        *App
	name       string
	fullscreen atomic.Bool // last value we asked for; only consulted when the driver cannot answer
}

func (aw *AppWindow) SetFullscreen(on bool) {
	aw.fullscreen.Store(on)
	aw.Window.SetFullscreen(on)
}

// IsFullscreen prefers the driver: on a driver that only records what it was
// told, leaving fullscreen through the window manager would invert the toggle.
func (aw *AppWindow) IsFullscreen() bool {
	if r, ok := aw.Window.(window.FullscreenReporter); ok {
		return r.IsFullscreen()
	}
	return aw.fullscreen.Load()
}

// OpenWindow opens an additional native window (bridge injected, IPC wired); zero
// Width/Height/URL fall back to main-window options. App mode only, after Run.
// Blocks on the UI thread - don't call from code already on it (OnReady, window
// event handlers); wrap those in a goroutine.
func (a *App) OpenWindow(opts window.Options) (*AppWindow, error) {
	a.mu.Lock()
	rt := a.rt
	a.mu.Unlock()
	if rt == nil {
		return nil, errors.New("scorix: OpenWindow requires app mode with a running runtime (call after Run has started)")
	}

	if opts.ID == mainWindowName {
		return nil, fmt.Errorf("scorix: OpenWindow: ID %q is the main window's; a second window would share its allowlist and saved state", opts.ID)
	}
	if opts.Width == 0 {
		opts.Width = a.opts.Width
	}
	if opts.Height == 0 {
		opts.Height = a.opts.Height
	}
	if opts.URL == "" {
		opts.URL = a.opts.URL
	}

	var restored windowState
	var hadState bool
	remember := opts.RememberState && opts.ID != ""
	if remember {
		if st, ok := a.loadWindowState(string(opts.ID)); ok {
			restored, hadState = st, true
			opts.Width, opts.Height = st.W, st.H
			if stateOnScreen(st, screensOf(rt)) {
				x, y := st.X, st.Y
				opts.X, opts.Y = &x, &y
				opts.Center = false
			}
		}
	}

	type result struct {
		w   *AppWindow
		err error
	}
	ch := make(chan result, 1)
	rt.Dispatch(func() { // Manager.New must run on the UI thread
		if opts.ID != "" && a.windowNamed(string(opts.ID)) {
			ch <- result{nil, fmt.Errorf("scorix: OpenWindow: a window %q is already open", opts.ID)}
			return
		}
		aw, err := a.attachWindow(rt, opts, string(opts.ID))
		if err == nil {
			aw.Show()
			if hadState && restored.Maximized {
				aw.Maximize()
			}
			if remember {
				a.hookWindowState(rt, aw, string(opts.ID))
			}
		}
		ch <- result{aw, err}
	})
	r := <-ch
	return r.w, r.err
}

func (a *App) windowNamed(name string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, aw := range a.wins {
		if aw.name == name {
			return true
		}
	}
	return false
}

// Quit stops the native event loop (app mode); no-op if none running.
func (a *App) Quit() {
	a.mu.Lock()
	rt := a.rt
	a.mu.Unlock()
	if rt != nil {
		rt.Quit()
	}
}

func (a *App) MainWindow() *AppWindow {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.main
}

func (a *App) Show() {
	a.mu.Lock()
	rt, main := a.rt, a.main
	a.mu.Unlock()
	if rt == nil || main == nil {
		return
	}
	rt.Dispatch(func() {
		main.Show()
		main.Focus()
	})
}

const contextMenuGuardJS = `document.addEventListener("contextmenu",function(e){e.preventDefault()},true);`

// MUST run on the UI thread (Manager.New contract).
func (a *App) attachWindow(rt window.Runtime, opts window.Options, name string) (*AppWindow, error) {
	scripts := make([]string, 0, 3)
	if a.opts.Security != nil && !a.cfg.Security.AllowRightClick {
		scripts = append(scripts, contextMenuGuardJS)
	}
	scripts = append(scripts, bridgeJS)
	if opts.InitScript != "" {
		scripts = append(scripts, opts.InitScript)
	}
	opts.InitScript = strings.Join(scripts, "\n;")

	w, err := rt.Windows().New(opts)
	if err != nil {
		return nil, err
	}
	view := w.View()
	// One serialized writer per view (RPC replies + broadcast/EmitTo): native
	// PostMessage isn't assumed concurrency-safe, so Emit must not interleave a Send.
	var wmu sync.Mutex
	send := func(raw []byte) error {
		wmu.Lock()
		defer wmu.Unlock()
		return view.PostMessage(raw)
	}
	d := ipc.NewDispatcher(a.reg, send)
	d.SetReplyHandler(a.handleCallReply)
	local := caller(context.Background(), kernel.ViaIPC, LocalPrincipal())
	d.BindContext(local)
	view.OnMessage(d.Handle)
	b := &ipc.NativeBridge{Dispatcher: d}
	sid := a.addSenderAs(local, func(raw []byte) { _ = send(raw) })
	b.BindClient(ipc.ClientID(sid))
	aw := &AppWindow{Window: w, Client: ipc.ClientID(sid), app: a, name: name}
	a.mu.Lock()
	a.bridges = append(a.bridges, b)
	a.wins[aw.Client] = aw
	a.mu.Unlock()
	w.On(window.EventFileDrop, func(d window.EventData) {
		a.mu.Lock()
		fns := append([]func(*AppWindow, []string){}, a.fileDropFns...)
		a.mu.Unlock()
		for _, fn := range fns {
			fn(aw, d.Files)
		}
		a.EmitTo(aw.Client, "sys:file-drop", map[string]any{"paths": d.Files, "x": d.X, "y": d.Y})
	})
	// On close, cancel the bridge's handlers too: else a long-lived stream (monitor,
	// pubsub) leaks a goroutine per closed window - native PostMessage can't report
	// the gone client.
	w.On(window.EventClose, func(window.EventData) {
		a.removeSender(sid)
		a.mu.Lock()
		delete(a.wins, aw.Client)
		for i, x := range a.bridges {
			if x == b {
				a.bridges = append(a.bridges[:i], a.bridges[i+1:]...)
				break
			}
		}
		a.mu.Unlock()
		// winClose lets Run's teardown wait for this drain before stopping modules.
		a.winClose.Add(1)
		go func() {
			defer a.winClose.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = b.Close(ctx)
		}()
	})
	return aw, nil
}
