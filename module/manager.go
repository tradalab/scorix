package module

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"

	"github.com/tradalab/scorix/config"
	"github.com/tradalab/scorix/logger"
)

type Manager struct {
	registry *Registry
	cfg      *config.Config
	ipcCore  Core
	states   map[string]State
	order    []string
	mu       sync.RWMutex
	appCtrl  AppController

	// Untrusted runtime overlay `modules:` section; only env-tagged fields consult it, so sealed fields stay immutable.
	runtimeModules map[string]any
}

func NewManager(cfg *config.Config, ipcCore Core, appCtrl AppController) *Manager {
	return &Manager{
		registry: NewRegistry(),
		cfg:      cfg,
		ipcCore:  ipcCore,
		states:   make(map[string]State),
		appCtrl:  appCtrl,
	}
}

// Registered reports whether a module of this name is already in.
func (m *Manager) Registered(name string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, ok := m.states[name]
	return ok
}

// Register does NOT load the module yet.
func (m *Manager) Register(mod Module) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.registry.Register(mod)
	m.states[mod.Name()] = StateRegistered
	if _, first := mod.(FirstLoader); first {
		at := 0
		for at < len(m.order) && m.loadsFirst(m.order[at]) {
			at++
		}
		m.order = slices.Insert(m.order, at, mod.Name())
		return
	}
	m.order = append(m.order, mod.Name())
}

func (m *Manager) loadsFirst(name string) bool {
	mod, ok := m.registry.Get(name)
	if !ok {
		return false
	}
	_, first := mod.(FirstLoader)
	return first
}

// Reads the EMBEDDED config only - sealed against the runtime overlay: letting an
// untrusted overlay enable a capability-bearing module is privilege escalation.
func (m *Manager) IsEnabled(name string) bool {
	if m.cfg == nil || m.cfg.Modules == nil {
		return false
	}
	entry, ok := toStringMap(m.cfg.Modules[name])
	if !ok {
		return false
	}
	enabled, _ := entry["enabled"].(bool)
	return enabled
}

func (m *Manager) moduleSectionCfg(name string) map[string]any {
	if m.cfg == nil || m.cfg.Modules == nil {
		return nil
	}
	entry, ok := toStringMap(m.cfg.Modules[name])
	if !ok {
		return nil
	}
	return entry
}

func (m *Manager) SetAppController(c AppController) {
	m.mu.Lock()
	m.appCtrl = c
	m.mu.Unlock()
}

func (m *Manager) SetRuntimeModules(mods map[string]any) {
	m.mu.Lock()
	m.runtimeModules = mods
	m.mu.Unlock()
}

func (m *Manager) moduleFileCfg(name string) map[string]any {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.runtimeModules == nil {
		return nil
	}
	entry, _ := toStringMap(m.runtimeModules[name])
	return entry
}

// Raw, pre-allowlist overlay section - the sealed/overridable split is enforced later in Context.ApplyOverrides.
func (m *Manager) RuntimeModuleSection(name string) map[string]any {
	return m.moduleFileCfg(name)
}

func DataDir(appName string) string { return dataDir(appName) }

func dataDir(appName string) string {
	if appName == "" {
		appName = "scorix-app"
	}
	switch runtime.GOOS {
	case "windows":
		if dir := os.Getenv("APPDATA"); dir != "" {
			return filepath.Join(dir, appName)
		}
	case "darwin":
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, "Library", "Application Support", appName)
		}
	default:
		if dir := os.Getenv("XDG_DATA_HOME"); dir != "" {
			return filepath.Join(dir, appName)
		}
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, ".local", "share", appName)
		}
	}
	return filepath.Join(os.TempDir(), appName, "data")
}

// Load is a no-op if the module is disabled in config.
func (m *Manager) Load(name string) error {
	mod, ok := m.registry.Get(name)
	if !ok {
		return fmt.Errorf("module not found: %s", name)
	}

	if !m.IsEnabled(name) {
		logger.Info(fmt.Sprintf("[module] %s is disabled in config, skipping", name))
		return nil
	}

	if _, ok := mod.(Capable); !ok {
		if m.cfg != nil && m.cfg.Security.StrictModules {
			return fmt.Errorf("module %s declares no capability (implement module.Capable); refused under security.strict_modules", name)
		}
		logger.Warn(fmt.Sprintf("[module] %s declares no capability (implement module.Capable) - its mod:%s:* commands are UNGATED", name, name))
	}

	appName := m.cfg.App.Name
	var protocol string
	if len(m.cfg.App.Protocols) > 0 {
		protocol = m.cfg.App.Protocols[0]
	}
	ctx := newContext(name, m.ipcCore, appName, m.cfg.App.Version, m.cfg.App.Identifier, protocol,
		dataDir(appName), m.moduleSectionCfg(name), m.moduleFileCfg(name), m.appCtrl)
	ctx.Lookup = m.Get

	if err := safeOnLoad(mod, ctx); err != nil {
		return fmt.Errorf("module %s OnLoad: %w", name, err)
	}
	ctx.warnIfNothingRead()

	m.mu.Lock()
	m.states[name] = StateLoaded
	m.mu.Unlock()

	logger.Info("[module] loaded: " + name)
	return nil
}

func (m *Manager) LoadAll() error {
	m.mu.RLock()
	order := make([]string, len(m.order))
	copy(order, m.order)
	m.mu.RUnlock()

	for _, name := range order {
		if err := m.Load(name); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) Start(name string) error {
	mod, ok := m.registry.Get(name)
	if !ok {
		return fmt.Errorf("module not found: %s", name)
	}

	m.mu.RLock()
	state := m.states[name]
	m.mu.RUnlock()

	if state != StateLoaded {
		return nil
	}

	if err := safeOnStart(mod); err != nil {
		return fmt.Errorf("module %s OnStart: %w", name, err)
	}

	m.mu.Lock()
	m.states[name] = StateStarted
	m.mu.Unlock()

	logger.Info("[module] started: " + name)
	return nil
}

func (m *Manager) StartAll() error {
	m.mu.RLock()
	order := make([]string, len(m.order))
	copy(order, m.order)
	m.mu.RUnlock()

	for _, name := range order {
		if err := m.Start(name); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) Stop(name string) error {
	mod, ok := m.registry.Get(name)
	if !ok {
		return fmt.Errorf("module not found: %s", name)
	}

	m.mu.RLock()
	state := m.states[name]
	m.mu.RUnlock()

	if state != StateStarted {
		return nil
	}

	safeOnStop(mod)

	m.mu.Lock()
	m.states[name] = StateStopped
	m.mu.Unlock()

	logger.Info("[module] stopped: " + name)
	return nil
}

// StopAll stops modules in reverse registration order.
func (m *Manager) StopAll() {
	m.mu.RLock()
	order := make([]string, len(m.order))
	copy(order, m.order)
	m.mu.RUnlock()

	for i := len(order) - 1; i >= 0; i-- {
		_ = m.Stop(order[i])
	}
}

func (m *Manager) Unload(name string) error {
	mod, ok := m.registry.Get(name)
	if !ok {
		return fmt.Errorf("module not found: %s", name)
	}

	m.mu.RLock()
	state := m.states[name]
	m.mu.RUnlock()

	if state == StateRegistered {
		return nil
	}

	safeOnUnload(mod)

	m.mu.Lock()
	delete(m.states, name)
	m.mu.Unlock()

	logger.Info("[module] unloaded: " + name)
	return nil
}

// UnloadAll unloads modules in reverse registration order.
func (m *Manager) UnloadAll() {
	m.mu.RLock()
	order := make([]string, len(m.order))
	copy(order, m.order)
	m.mu.RUnlock()

	for i := len(order) - 1; i >= 0; i-- {
		_ = m.Unload(order[i])
	}
}

func (m *Manager) Get(name string) (Module, bool) {
	return m.registry.Get(name)
}

func GetTyped[T Module](mgr *Manager, name string) (T, bool) {
	mod, ok := mgr.registry.Get(name)
	if !ok {
		var zero T
		return zero, false
	}
	typed, ok := mod.(T)
	if !ok {
		var zero T
		return zero, false
	}
	return typed, true
}

func (m *Manager) List() []Module {
	return m.registry.List()
}

func (m *Manager) State(name string) State {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.states[name]
}
