package app

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/config"
	"github.com/tradalab/scorix/diag"
	"github.com/tradalab/scorix/internal/ipc"
	"github.com/tradalab/scorix/internal/origin"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/logger"
	"github.com/tradalab/scorix/menu"
	"github.com/tradalab/scorix/module"
	"github.com/tradalab/scorix/module/browser"
	"github.com/tradalab/scorix/singleinstance"
	"github.com/tradalab/scorix/webreq"
	"github.com/tradalab/scorix/webview"
	"github.com/tradalab/scorix/window"
)

var ErrAlreadyRunning = singleinstance.ErrAlreadyRunning

//go:embed scorix.js
var bridgeJS string

//go:embed devctl.js
var devCtlJS string

type Options struct {
	Title      string
	Width      int
	Height     int
	Identifier string
	URL        string                // scheme selects which Serve'd FS is the root, e.g. "scorix://app/index.html"
	Security   *config.SandboxConfig // non-nil gates module commands by allowlist + applies CSP in web mode; nil disables both

	Manifest []byte // embedded scorix.yaml seeding window/app/security + modules config; explicit Options win

	// RuntimeConfigPath (or SCORIX_CONFIG env) overlays external YAML, but only onto
	// env-tagged fields; sealed fields (security, updater keys) are dropped+logged.
	// Precedence: env > runtime_file > embedded.
	RuntimeConfigPath string

	WebToken string // non-empty gates web mode behind a shared secret; empty trusts the network (loopback only). No-op in app mode.

	Menu menu.Menu // menu bar of the main window; roles resolve per platform

	// OpenExternal gets each URL a person clicked toward that a window kept out because it
	// leaves the app's origin. Nil opens http, https and mailto in the system browser.
	OpenExternal func(url string)

	// WebHosts are the Host values web mode answers besides loopback, IP literals and the public
	// origin: a name, name:port, *.domain, or * for any name behind a sign-in; SCORIX_WEB_HOSTS adds more.
	WebHosts []string
	// HSTS is the Strict-Transport-Security value sent on HTTPS responses; "" is SCORIX_WEB_HSTS,
	// else max-age=31536000, and "off" sends none.
	HSTS string

	// WebInsecure lets web mode serve a non-loopback address with no WebToken, as
	// SCORIX_WEB_INSECURE=1 does; without either RunWeb refuses to start there.
	WebInsecure bool

	// Policy decides each permission a command's Rule names; nil grants every permission.
	Policy kernel.Policy
	// Audit gets every call whose Rule sets Audit, refused ones too; nil writes an "audit" log line
	// without the request.
	Audit kernel.Auditor
	// Verify asks the person at the device to prove they are there, for unlock and local-bio
	// step-up; nil uses the biometric prompt, which only Android has.
	Verify func(ctx context.Context, reason string, allowPIN bool) error
	// Authz turns on permission checks through an authz engine; see Authz.
	Authz Authz
	// Auth signs people in on the web, such as auth.New from github.com/tradalab/scorix/auth;
	// nil gates web mode with WebToken alone.
	Auth Auth
	// Lifetimes sets how long core trusts a past check; zero fields keep the defaults.
	Lifetimes Lifetimes
}

type App struct {
	lock    *appLock
	reg     *ipc.Registry
	limiter kernel.Limiter
	running kernel.InFlight
	opts    Options
	schemes map[string]fs.FS
	ready   []func(*App)

	cfg         *config.Config
	mods        *module.Manager
	defaultMods []module.Module // DefaultModule, registered at startup if still absent

	mu      sync.Mutex
	senders map[int]*senderChan // event broadcast targets (window + ws conns)
	sendSeq int
	started bool
	seq     atomic.Uint64

	rt       window.Runtime          // running native runtime (app mode); for OpenWindow/Quit
	main     *AppWindow              // window Run opened; nil before RuntimeReady / in web mode
	menu     menu.Menu               // SetMenu before Run; applied once main exists
	menuSet  bool                    // SetMenu was called: nil then means "no bar", not "use Options.Menu"
	wins     map[ClientID]*AppWindow // caller-window resolution for win:* commands
	bridges  []*ipc.NativeBridge     // per-window dispatchers, drained on shutdown
	winClose sync.WaitGroup          // per-window async Close goroutines (app mode)

	sysHandlers map[window.RuntimeEvent][]func() // OnSystemEvent subscribers, registered pre-Run
	rules       map[string]kernel.Rule
	reqTypes    map[string]reflect.Type
	eventRules  map[string]kernel.Rule

	auth         Auth
	authNames    *authNames
	attaching    *authNames
	authSealed   bool
	authErr      error
	authPrepared sync.Once
	authzOnce    sync.Once
	guarded      bool
	people       bool
	webPort      string
	authorizer   atomic.Pointer[authz.Authorizer]

	shortcuts   []shortcut
	openURLFns  []func(string)
	claimFns    []func(string) bool
	openFileFns []func(string)
	fileDropFns []func(*AppWindow, []string)
	launchURLs  []string // everything this process was asked to open, for sys:launch
	launchFiles []string

	// What each granted name in security.allowlist stands for, and what each
	// handler asked for. Guarded because ipc.Registry.Command locks: a module
	// may register a handler from any goroutine, at any time.
	permMu   sync.RWMutex
	permSets map[module.Permission][]module.Permission
	gated    []gatedHandler

	blobs map[string]blobEntry
	calls map[string]pendingCall // in-flight reverse RPCs, keyed by frame id

	devctl *devControl // dev-time control socket; nil unless SCORIX_DEV_CONTROL asked for it

	mcpTools []MCPTool
	cliCmds  []CLICommand
	cli      *cliServer
	mcpHost  bool // Run only; web mode never serves MCP
	mcp      *mcpServer
	mcpMu    sync.Mutex // one start or stop at a time, so the endpoint on disk names the live socket

	// Shutdown leaves hijacked /ipc connections alone; RunWeb closes and drains them.
	wsMu     sync.Mutex
	wsConns  map[*websocket.Conn]struct{}
	wsWG     sync.WaitGroup
	wsClosed bool

	cliStop chan struct{}
}

func (a *App) OnSystemEvent(evt window.RuntimeEvent, fn func()) {
	a.mu.Lock()
	if a.sysHandlers == nil {
		a.sysHandlers = map[window.RuntimeEvent][]func(){}
	}
	a.sysHandlers[evt] = append(a.sysHandlers[evt], fn)
	a.mu.Unlock()
}

// senderChan is a per-client outbound queue drained in order by a dedicated
// goroutine, so one stalled client can't head-of-line-block the others (broadcast
// drops to a full queue instead of blocking).
type senderChan struct {
	ch   chan outbound
	done chan struct{}
	who  context.Context
	seen map[string]seenDecision
}

var newDriver = defaultDriver // indirected so tests substitute the headless driver

func New(opts Options) (*App, error) {
	hasManifest := len(opts.Manifest) > 0
	cfg, runtimeModules, err := resolveConfig(opts)
	if err != nil {
		return nil, err
	}

	// Seed Options from resolved config; explicit Options win. Security seeds only
	// from a manifest - nil otherwise keeps the back-compat "no gating" default.
	if opts.Title == "" {
		opts.Title = cfg.Window.Title
	}
	if opts.Identifier == "" {
		opts.Identifier = cfg.App.Identifier
	}
	if opts.Width == 0 {
		opts.Width = cfg.Window.Width
	}
	if opts.Height == 0 {
		opts.Height = cfg.Window.Height
	}
	if hasManifest && opts.Security == nil {
		sec := cfg.Security
		opts.Security = &sec
	}

	if opts.Width == 0 {
		opts.Width = 1024
	}
	if opts.Height == 0 {
		opts.Height = 768
	}

	a := &App{
		reg:     ipc.NewRegistry(),
		limiter: kernel.NewMemoryLimiter(),
		running: kernel.NewMemoryInFlight(),
		opts:    opts,
		schemes: map[string]fs.FS{},
		senders: map[int]*senderChan{},
		wins:    map[ClientID]*AppWindow{},
		cfg:     cfg,
	}
	a.reg.SetGate(a.gate)
	a.registerAuthCommands()
	a.registerWindowCommands()
	a.registerLaunchCommand()
	a.registerMCPCommands()
	a.registerCLIInstallCommands()
	if a.cfg.App.Name == "" {
		a.cfg.App.Name = opts.Identifier
	}
	if opts.Security != nil {
		a.cfg.Security = *opts.Security
	}
	a.reg.SetRevealSecrets(a.cfg.Security.RevealSecrets)
	first := opts.Auth
	if first == nil {
		first = &tokenAuth{}
	}
	if err := a.attachAuth(first); err != nil {
		return nil, err
	}
	if err := a.registerLock(); err != nil {
		return nil, err
	}
	a.mods = module.NewManager(a.cfg, &moduleCore{reg: a.reg, app: a}, nil)
	a.mods.SetRuntimeModules(runtimeModules)
	// Armed here, not in Run: a panic during module load or in web mode has to
	// leave the same trail as one from a window. Two cases stay out: a nameless app
	// (DataDir falls back to a shared bucket where two apps' crashes would mix) and
	// a test binary, which has no business writing into the real user data dir.
	if name := a.cfg.App.Name; name != "" && !testing.Testing() {
		if err := diag.Init(diag.Options{
			Dir:     CrashDir(name),
			App:     name,
			Version: a.cfg.App.Version,
		}); err != nil {
			logger.Warn("app: crash diagnostics disabled", "err", err)
		}
	}
	return a, nil
}

// Shared with RunMCPProxy, which must find the same data dir without New's side effects.
func resolveConfig(opts Options) (*config.Config, map[string]any, error) {
	hasManifest := len(opts.Manifest) > 0
	cfg := &config.Config{Modules: map[string]any{}}

	if hasManifest {
		mf, err := config.FromBytes(opts.Manifest)
		if err != nil {
			return nil, nil, fmt.Errorf("app: parse manifest: %w", err)
		}
		cfg = mf
		if cfg.Modules == nil {
			cfg.Modules = map[string]any{}
		}
	}

	// Applied even without a manifest so the no-manifest path still honors SCORIX_* env.
	raw, err := loadRuntimeOverlay(opts.RuntimeConfigPath)
	if err != nil {
		return nil, nil, err
	}
	if err := config.ApplyOverlays(cfg, raw); err != nil {
		return nil, nil, fmt.Errorf("app: apply runtime overlay: %w", err)
	}
	// No-manifest cfg has no CSP; "default" keeps 'unsafe-inline' for the injected bridge.
	if !hasManifest && cfg.Security.CSP == "" {
		cfg.Security.CSP = "default"
	}
	// No-manifest path skips DefaultConfig, so default the main window to resizable
	// (a bare Options{} would otherwise create a non-resizable window).
	if !hasManifest {
		cfg.Window.Resizable = true
	}
	// Re-validate: the overlay can push out-of-range values past FromBytes's check.
	if err := cfg.Validate(); err != nil {
		return nil, nil, fmt.Errorf("app: validate config after overrides: %w", err)
	}
	var runtimeModules map[string]any
	if raw != nil {
		runtimeModules = config.AsStringMap(raw["modules"])
	}
	return cfg, runtimeModules, nil
}

// CrashDir is where crash reports land for an app, so a support request can ask
// for one path instead of a per-OS explanation.
func CrashDir(appName string) string { return diag.Dir(module.DataDir(appName)) }

// loadRuntimeOverlay reads path, falling back to SCORIX_CONFIG; nil when neither is set.
func loadRuntimeOverlay(path string) (map[string]any, error) {
	if path == "" {
		path = os.Getenv("SCORIX_CONFIG")
	}
	if path == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("app: read runtime config %q: %w", path, err)
	}
	raw, err := config.RawMap(data)
	if err != nil {
		return nil, fmt.Errorf("app: %w", err)
	}
	logger.Info("app: loaded runtime config overlay", "path", path)
	return raw, nil
}

// nil Options.Security allows every capability (back-compat).
// An entry naming the permission exactly decides, true or false, so an app can
// grant a set and take one atom back out of it; otherwise any granted name that
// expands to it is enough. An allowlist nobody wrote grants nothing.
func (a *App) permitted(p module.Permission) bool {
	if a.opts.Security == nil {
		return true
	}
	if p == "" {
		return true // a module that declares no capability is ungated; Load says so
	}
	return a.grants(a.cfg.Security.Allowlist, p)
}

func (a *App) permittedIn(ctx context.Context, p module.Permission) bool {
	if !a.permitted(p) {
		return false
	}
	if a.opts.Security == nil || p == "" {
		return true
	}
	own, ok := a.cfg.Security.Windows[a.callerWindowName(ctx)]
	if !ok {
		return true
	}
	return a.grants(own.Allowlist, p)
}

func (a *App) openExternal(url string) {
	if a.opts.OpenExternal != nil {
		a.opts.OpenExternal(url)
		return
	}
	if err := browser.OpenExternal(context.Background(), url); err != nil {
		logger.Warn("a link out of the app's origin was not opened", "err", err)
	}
}

func (a *App) callerWindowName(ctx context.Context) string {
	id, ok := ipc.ClientFrom(ctx)
	if !ok {
		return ""
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if aw := a.wins[id]; aw != nil {
		return aw.name
	}
	return ""
}

func (a *App) grants(list config.Allowlist, p module.Permission) bool {
	if v, ok := list[string(p)]; ok {
		return v
	}
	a.permMu.RLock()
	defer a.permMu.RUnlock()
	for name, granted := range list {
		if !granted {
			continue
		}
		if slices.Contains(a.permSets[module.Permission(name)], p) {
			return true
		}
	}
	return false
}

// Kept so startup can name the handlers the manifest leaves denied: a missing
// allowlist line is otherwise silent until someone clicks the button.
type gatedHandler struct {
	topic    string
	needs    module.Permission
	atDevice bool
}

func cspValue(s string) string {
	switch s {
	case "", "none":
		return ""
	case "default":
		return "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; media-src 'self' blob:; connect-src 'self' ws: wss:"
	case "hashed":
		return "default-src 'self'; script-src 'self' " + hashedSource + "; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; media-src 'self' blob:; connect-src 'self' ws: wss:; object-src 'none'; base-uri 'self'"
	case "strict":
		return "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; object-src 'none'; base-uri 'self'"
	default:
		return s
	}
}

func (a *App) Command(name string, fn ipc.CmdFunc) {
	if strings.HasPrefix(name, "win:") || strings.HasPrefix(name, "mod:") {
		logger.Warn("app: Command overrides a framework namespace", "name", name)
	}
	a.noteRegistered(name)
	a.reg.Command(name, filteredCommand(fn))
}

func (a *App) noteRegistered(name string) {
	a.mu.Lock()
	a.noteAuthName(func(n *authNames) *[]string { return &n.commands }, name)
	a.mu.Unlock()
}

// Event registers a one-way handler for scorix.emit from JS.
func (a *App) Event(name string, fn ipc.EvtFunc) {
	a.noteRegistered(name)
	a.reg.Event(name, fn)
}

func (a *App) Serve(scheme string, fsys fs.FS) {
	a.mu.Lock()
	a.schemes[scheme] = fsys
	a.mu.Unlock()
}

// OnReady runs fn once the app is up (window shown / server listening).
func (a *App) OnReady(fn func(*App)) { a.ready = append(a.ready, fn) }

func (a *App) eventEnvelope(name string, data any) ([]byte, json.RawMessage, error) {
	payload, err := json.Marshal(data)
	if err != nil {
		return nil, nil, err
	}
	msg, err := json.Marshal(webview.Message{
		ID:    "go-" + strconv.FormatUint(a.seq.Add(1), 10),
		Kind:  "event",
		Name:  name,
		State: "dispatch",
		Data:  payload,
	})
	return msg, payload, err
}

// Emit broadcasts a one-way event to every connected frontend (scorix.on), or, when an
// EventRule names a permission for it, to those whose caller holds it.
func (a *App) Emit(name string, data any) {
	msg, payload, err := a.eventEnvelope(name, data)
	if err != nil {
		logger.Error("app: emit marshal failed", "event", name, "err", err)
		return
	}
	a.broadcast(msg, a.accessOf(name, payload))
}

// EmitTo sends a one-way event to a single frontend, reporting whether it was
// still connected. Prefer over Emit for per-request follow-ups.
func (a *App) EmitTo(client ClientID, name string, data any) bool {
	msg, payload, err := a.eventEnvelope(name, data)
	if err != nil {
		logger.Error("app: emitTo marshal failed", "event", name, "err", err)
		return false
	}
	a.mu.Lock()
	s, ok := a.senders[int(client)]
	a.mu.Unlock()
	if ok {
		s.offer(outbound{msg: msg, access: a.accessOf(name, payload)})
	}
	return ok
}

func (a *App) broadcast(msg []byte, access eventAccess) {
	a.mu.Lock()
	chs := make([]*senderChan, 0, len(a.senders))
	for _, s := range a.senders {
		chs = append(chs, s)
	}
	a.mu.Unlock()
	for _, s := range chs {
		s.offer(outbound{msg: msg, access: access})
	}
}

func (s *senderChan) enqueue(msg []byte) { s.offer(outbound{msg: msg}) }

func (s *senderChan) offer(o outbound) {
	select {
	case s.ch <- o:
	default:
		logger.Warn("app: dropped event - client outbound queue full")
	}
}

func (a *App) addSenderAs(who context.Context, write func([]byte)) int {
	s := &senderChan{ch: make(chan outbound, 64), done: make(chan struct{}), who: who}
	a.mu.Lock()
	a.sendSeq++
	id := a.sendSeq
	a.senders[id] = s
	a.mu.Unlock()
	go func() {
		for {
			select {
			case o := <-s.ch:
				if a.mayReceive(s, o.access) {
					write(o.msg)
				}
			case <-s.done:
				return
			}
		}
	}()
	return id
}

func (a *App) removeSender(id int) {
	a.mu.Lock()
	s, ok := a.senders[id]
	if ok {
		delete(a.senders, id)
	}
	a.mu.Unlock()
	if ok {
		close(s.done) // map-delete guard guarantees a single close; never closes s.ch
		a.failCallsFor(ClientID(id))
	}
}

// Run opens the main native window and blocks on the event loop until the last
// window closes or Quit is called. Additional windows: OpenWindow.
func (a *App) Run() error {
	if err := a.refuseUnopenableLock(); err != nil {
		return err
	}
	if a.cfg.App.SingleInstance {
		lock, err := singleinstance.Acquire(a.opts.Identifier, func(args []string) {
			a.Show()
			a.dispatchOpenArgs(args)
		})
		if err != nil {
			if err == ErrAlreadyRunning {
				logger.Info("app: another instance is already running - asked it to show and exiting")
			}
			return err
		}
		defer lock.Release()
	}

	a.registerOSHandlers()
	installDesktopEntry(a.opts.Identifier)
	rt, err := newDriver().NewRuntime(window.RuntimeConfig{
		Identifier:       a.opts.Identifier,
		NoWebviewSandbox: a.cfg.Security.WebviewSandbox != nil && !*a.cfg.Security.WebviewSandbox,
		OpenExternal:     a.openExternal,
		FrameSources:     origin.FrameSources(cspValue(a.cfg.Security.CSP)),
	})
	if err != nil {
		return err
	}
	a.mu.Lock()
	schemes := make(map[string]fs.FS, len(a.schemes))
	for scheme, fsys := range a.schemes {
		schemes[scheme] = fsys
	}
	a.mu.Unlock()
	for scheme, fsys := range schemes {
		rt.RegisterScheme(scheme, a.schemeWithBlobs(webview.SchemeFromFS(fsys)))
	}

	a.mods.SetAppController(&appController{a: a})
	if err := a.startModules(); err != nil { // registers handlers into reg
		return err
	}
	defer a.stopModules()
	if err := a.startAuthz(context.Background(), false); err != nil {
		return err
	}
	// Before the modules stop: a tool call must not land on a torn-down database.
	a.openMCP()
	defer a.closeMCP()
	a.openCLI()
	defer a.closeCLI()

	a.mu.Lock()
	a.rt = rt
	a.mu.Unlock()

	// SCORIX_DEV_URL (set by `scorix dev`) points at a frontend dev server for HMR.
	mainURL := a.opts.URL
	devURL := os.Getenv("SCORIX_DEV_URL")
	if devURL != "" {
		logger.Info("app: dev mode - loading frontend from dev server", "url", devURL)
		mainURL = devURL
	}

	for _, evt := range []window.RuntimeEvent{
		window.RuntimeThemeChanged, window.RuntimeSuspend, window.RuntimeResume,
		window.RuntimeBackground, window.RuntimeForeground, window.RuntimeLowMemory,
	} {
		rt.On(evt, func() {
			a.mu.Lock()
			fns := append([]func(){}, a.sysHandlers[evt]...)
			a.mu.Unlock()
			for _, fn := range fns {
				fn()
			}
			a.Emit("sys:"+string(evt), nil)
		})
	}

	rt.On(window.RuntimeReady, func() {
		mainOpts := window.Options{
			Title:       a.opts.Title,
			Width:       a.opts.Width,
			Height:      a.opts.Height,
			MinWidth:    a.cfg.Window.MinWidth,
			MinHeight:   a.cfg.Window.MinHeight,
			MaxWidth:    a.cfg.Window.MaxWidth,
			MaxHeight:   a.cfg.Window.MaxHeight,
			Resizable:   a.cfg.Window.Resizable,
			Frameless:   a.cfg.Window.Frameless,
			AlwaysOnTop: a.cfg.Window.AlwaysOnTop,
			HideOnClose: a.cfg.Window.HideOnClose,
			DevTools:    a.cfg.Window.Debug || devURL != "",
			FileDrop:    a.cfg.Window.FileDrop,
			Secure:      a.cfg.Window.Secure,
			Theme:       a.cfg.Window.Theme,
			Backdrop:    a.cfg.Window.Backdrop,
			Center:      true,
			URL:         mainURL,
			IconPath:    a.cfg.App.Icon,
			InitScript:  devControlScript(),
		}
		var restored windowState
		var hadState bool
		if a.cfg.Window.RememberState {
			if st, ok := a.loadWindowState(mainWindowName); ok {
				restored, hadState = st, true
				mainOpts.Width, mainOpts.Height = st.W, st.H
				if stateOnScreen(st, screensOf(rt)) {
					x, y := st.X, st.Y
					mainOpts.X, mainOpts.Y = &x, &y
					mainOpts.Center = false
				}
			}
		}
		aw, err := a.attachWindow(rt, mainOpts, mainWindowName)
		if err != nil {
			logger.Error("app: failed to open main window - quitting", "err", err)
			rt.Quit()
			return
		}
		a.mu.Lock()
		a.main = aw
		m, set := a.menu, a.menuSet
		a.mu.Unlock()
		if !set {
			m = a.opts.Menu
		}
		if len(m) > 0 {
			a.applyMenu(aw, m)
		}
		// Before ready, not after: Quit fires before-quit on the CALLER's goroutine,
		// so a consumer quitting on ready would beat this and lose its state.
		if a.cfg.Window.RememberState {
			a.hookWindowState(rt, aw, mainWindowName)
		}
		for _, fn := range a.ready {
			fn(a)
		}
		// Last, so the handlers above configure the window before it is seen. The
		// restored state is therefore not in place at ready; what must be, goes above.
		aw.Show()
		go a.registerShortcuts(rt) // NOT inline: RegisterHotkey blocks in a message loop that has not started yet
		if hadState && restored.Maximized {
			aw.Maximize()
		}
		// Launch args (a protocol/file-type start) go out only now: earlier and
		// neither the Go handlers nor a loaded frontend could have seen them.
		go a.dispatchOpenArgs(launchArgs())
		if o, ok := rt.(window.URLOpener); ok {
			o.OnOpenURL(func(u string) { a.dispatchOpenArgs([]string{u}) })
		}
	})
	err = rt.Run()

	// Drain in-flight handlers before the deferred stopModules tears down modules
	// (DB, etc.) underneath them; winClose covers mid-session window-close drains.
	a.mu.Lock()
	a.rt = nil
	a.main = nil
	bridges := a.bridges
	a.bridges = nil
	a.mu.Unlock()
	if len(bridges) > 0 {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		for _, b := range bridges {
			_ = b.Close(ctx)
		}
		cancel()
	}
	a.winClose.Wait()
	return err
}

var upgrader = websocket.Upgrader{CheckOrigin: sameOrigin}

func sameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Host, webreq.Of(r).Host)
}

// WebAddr is the resolved web listen address from config, defaulting to
// 127.0.0.1:8080 (loopback, secure by default).
func (a *App) WebAddr() string {
	host := a.cfg.Web.Host
	if host == "" {
		host = "127.0.0.1"
	}
	port := a.cfg.Web.Port
	if port == 0 {
		port = 8080
	}
	return fmt.Sprintf("%s:%d", host, port)
}

func (a *App) warnWebExposure() {
	if a.opts.Security == nil {
		logger.Warn("scorix web: no security config - all module capabilities are allowed; ship a manifest with security.allowlist to gate them")
	}
}

func (a *App) refuseOpenWeb(addr string) error {
	host := addr
	if h, _, err := net.SplitHostPort(addr); err == nil {
		host = h
	}
	if err := a.prepareAuth(); err != nil {
		return err
	}
	a.mu.Lock()
	guarded := a.guarded
	a.mu.Unlock()
	if isLoopbackHost(host) || guarded {
		return nil
	}
	if a.opts.WebInsecure || os.Getenv("SCORIX_WEB_INSECURE") == "1" {
		logger.Warn("scorix web: serving a non-loopback address with no sign-in - every network client is trusted", "addr", addr)
		return nil
	}
	return fmt.Errorf("scorix web: %s is reachable from the network and nothing signs callers in; set a web token (Options.WebToken), a sign-in (SCORIX_WEB_LOCAL=1, SCORIX_WEB_PEERS, SCORIX_WEB_OIDC_ISSUER, SCORIX_WEB_HTPASSWD, SCORIX_WEB_PROXY_PRESET or SCORIX_WEB_TRUSTED_HEADER), or SCORIX_WEB_INSECURE=1 to serve it open on purpose", addr)
}

// isLoopbackHost reports whether host is loopback-only; empty or 0.0.0.0/:: (all
// interfaces, exposed) returns false.
func isLoopbackHost(host string) bool {
	switch host {
	case "localhost", "127.0.0.1", "::1":
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// RunWeb serves the app to browsers: assets over HTTP (bridge injected) and IPC
// over a WebSocket at /ipc. Empty addr resolves to WebAddr().
func (a *App) RunWeb(addr string) error {
	if addr == "" {
		addr = a.WebAddr()
	}
	a.warnWebExposure()
	if err := a.refuseOpenWeb(addr); err != nil {
		return err
	}
	if err := a.refuseUnnamedHosts(addr); err != nil {
		return err
	}
	if _, port, err := net.SplitHostPort(addr); err == nil && port != "0" {
		a.mu.Lock()
		a.webPort = port
		a.mu.Unlock()
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := a.startModules(); err != nil {
		return err
	}
	_ = a.startAuthz(ctx, true)
	h := a.Handler()
	defer a.stopModules()
	if err := a.authFailure(); err != nil {
		return err
	}
	if err := a.serveAuth(ctx, addr); err != nil {
		return err
	}
	a.openCLI()
	defer a.closeCLI()
	for _, fn := range a.ready {
		fn(a)
	}
	// ReadHeaderTimeout for slowloris defense; Read/Write unset - /ipc and streaming
	// replies are long-lived.
	srv := &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	srv.RegisterOnShutdown(a.closeWebSockets)
	shutDone := make(chan struct{})
	go func() {
		defer close(shutDone)
		<-ctx.Done()
		// So a second Ctrl-C during the drain kills the process.
		stop()
		shut, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shut)
	}()
	err := srv.ListenAndServe()
	if !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	// ListenAndServe returns as Shutdown starts, not when it ends.
	<-shutDone
	a.waitWebSockets(5 * time.Second)
	return nil
}

func (a *App) closeWebSockets() {
	a.wsMu.Lock()
	defer a.wsMu.Unlock()
	a.wsClosed = true
	for c := range a.wsConns {
		_ = c.Close()
	}
}

func (a *App) waitWebSockets(limit time.Duration) {
	done := make(chan struct{})
	go func() { a.wsWG.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(limit):
		logger.Warn("app: an IPC call was still running when web mode stopped waiting for it")
	}
}

// Handler builds the web-mode HTTP handler (assets + /ipc WebSocket). Exposed for
// mounting or httptest.
func (a *App) Handler() http.Handler {
	_ = a.prepareAuth()
	_ = a.startModules()
	_ = a.startAuthz(context.Background(), true)
	fsys := a.rootFS()
	a.mu.Lock()
	port := a.webPort
	a.mu.Unlock()
	hosts, hsts, err := a.webGuard(port)
	if err != nil {
		a.failAuth(err)
	}

	mux := http.NewServeMux()
	a.mountAuth(mux)
	mux.HandleFunc("/ipc", func(w http.ResponseWriter, r *http.Request) {
		who, _, err := a.webCaller(r)
		if err != nil {
			refuseWeb(w, err)
			return
		}
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		a.wsMu.Lock()
		// After shutdown began: untracked, it would outlive the modules, and
		// wsWG must not grow while RunWeb waits on it.
		if a.wsClosed {
			a.wsMu.Unlock()
			return
		}
		if a.wsConns == nil {
			a.wsConns = map[*websocket.Conn]struct{}{}
		}
		a.wsConns[c] = struct{}{}
		a.wsWG.Add(1)
		a.wsMu.Unlock()
		defer func() {
			a.wsMu.Lock()
			delete(a.wsConns, c)
			a.wsMu.Unlock()
			a.wsWG.Done()
		}()

		var wmu sync.Mutex
		send := func(b []byte) error {
			wmu.Lock()
			defer wmu.Unlock()
			_ = c.SetWriteDeadline(time.Now().Add(10 * time.Second)) // bound: a stalled client must not wedge the shared sender
			return c.WriteMessage(websocket.TextMessage, b)
		}
		d := ipc.NewDispatcher(a.reg, send)
		d.SetReplyHandler(a.handleCallReply)
		d.BindContext(who)
		// Broadcast (Emit) shares this write mutex but ignores the per-write error;
		// the rpc Send path propagates it.
		id := a.addSenderAs(who, func(b []byte) { _ = send(b) })
		d.BindClient(ipc.ClientID(id))
		// LIFO: removeSender (stop broadcasting) runs before Close (cancel+drain handlers).
		defer func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = d.Close(ctx)
			cancel()
		}()
		defer a.removeSender(id)

		gone := make(chan struct{})
		defer close(gone)
		touch := a.watchSession(r, who, gone, func() {
			if b, err := json.Marshal(map[string]any{"kind": "event", "name": "sys:auth:expired"}); err == nil {
				_ = send(b)
			}
			msg := websocket.FormatCloseMessage(closeSessionEnded, "the session has ended")
			_ = c.WriteControl(websocket.CloseMessage, msg, time.Now().Add(time.Second))
			_ = c.Close()
		})
		for {
			_, raw, err := c.ReadMessage()
			if err != nil {
				return
			}
			if !touch() {
				return
			}
			d.Handle(raw)
		}
	})
	mux.Handle("/", a.assetHandler(fsys))
	return guardHosts(hosts, hsts, mux)
}

// rootFS picks the web-root FS by the scheme in Options.URL.
func (a *App) rootFS() fs.FS {
	a.mu.Lock()
	schemes := make(map[string]fs.FS, len(a.schemes))
	for scheme, fsys := range a.schemes {
		schemes[scheme] = fsys
	}
	a.mu.Unlock()

	if u, err := url.Parse(a.opts.URL); err == nil {
		if f, ok := schemes[u.Scheme]; ok {
			return f
		}
	}
	// Fallback only when exactly one scheme is registered.
	if len(schemes) == 1 {
		for _, f := range schemes {
			return f
		}
	}
	return nil
}

func (a *App) assetHandler(fsys fs.FS) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		who, fresh, err := a.webCaller(r)
		if err != nil {
			a.refuseWebPage(w, r, err)
			return
		}
		if fresh {
			if err := a.startSession(w, r, who); err != nil {
				refuseWeb(w, err)
				return
			}
			clean := *r.URL
			q := clean.Query()
			q.Del("token")
			clean.RawQuery = q.Encode()
			w.Header().Set("Referrer-Policy", "no-referrer")
			w.Header().Set("Cache-Control", "no-store")
			http.Redirect(w, r, clean.RequestURI(), http.StatusSeeOther)
			return
		}
		if fsys == nil {
			http.NotFound(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, blobPathPrefix) {
			if e, ok := a.blobFor(r.URL.Path); ok {
				if e.ct != "" {
					w.Header().Set("Content-Type", e.ct)
				}
				_, _ = w.Write(e.data)
				return
			}
			http.NotFound(w, r)
			return
		}
		name := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
		if name == "" {
			name = "index.html"
		}
		name, ok := webview.ResolveAsset(fsys, name)
		var data []byte
		var ctype string
		if ok {
			data, ctype, ok = readAsset(fsys, name)
		}
		if !ok {
			http.NotFound(w, r)
			return
		}
		if strings.Contains(ctype, "html") {
			data = injectBridge(data)
			if csp := cspValue(a.cfg.Security.CSP); csp != "" {
				w.Header().Set("Content-Security-Policy", policyFor(csp, data))
			}
		}
		w.Header().Set("Content-Type", ctype)
		_, _ = w.Write(data)
	})
}

func readAsset(fsys fs.FS, name string) ([]byte, string, bool) {
	f, err := fsys.Open(name)
	if err != nil {
		return nil, "", false
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, "", false
	}
	return data, webview.ContentTypeOf(name, data), true
}

func injectBridge(html []byte) []byte {
	js := bridgeJS
	if dev := devControlScript(); dev != "" {
		js += "\n;" + dev // both are IIFEs, and without the separator the first swallows the second
	}
	tag := "<script>" + js + "</script>"
	s := string(html)
	if i := strings.Index(strings.ToLower(s), "</head>"); i >= 0 {
		return []byte(s[:i] + tag + s[i:])
	}
	return []byte(tag + s)
}
