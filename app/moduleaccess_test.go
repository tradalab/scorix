package app

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/module"
	"github.com/tradalab/scorix/module/account"
	"github.com/tradalab/scorix/module/appupdate"
	"github.com/tradalab/scorix/module/audio"
	"github.com/tradalab/scorix/module/biometric"
	"github.com/tradalab/scorix/module/browser"
	"github.com/tradalab/scorix/module/clipboard"
	"github.com/tradalab/scorix/module/dialog"
	"github.com/tradalab/scorix/module/env"
	"github.com/tradalab/scorix/module/fs"
	"github.com/tradalab/scorix/module/geolocation"
	"github.com/tradalab/scorix/module/haptics"
	"github.com/tradalab/scorix/module/httpfetch"
	"github.com/tradalab/scorix/module/link"
	"github.com/tradalab/scorix/module/llm"
	"github.com/tradalab/scorix/module/logfwd"
	"github.com/tradalab/scorix/module/notification"
	"github.com/tradalab/scorix/module/recorder"
	"github.com/tradalab/scorix/module/review"
	"github.com/tradalab/scorix/module/scanner"
	"github.com/tradalab/scorix/module/share"
	shortcutmod "github.com/tradalab/scorix/module/shortcut"
	"github.com/tradalab/scorix/module/speech"
	"github.com/tradalab/scorix/module/sqlx"
	"github.com/tradalab/scorix/module/store"
	"github.com/tradalab/scorix/module/systemtray"
	"github.com/tradalab/scorix/module/template"
	"github.com/tradalab/scorix/module/updater"
	"github.com/tradalab/scorix/module/widget"
)

func loadBuiltinModules(t *testing.T, a *App) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "data"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("APPDATA", filepath.Join(home, "data"))
	a.SetModuleConfig("account", map[string]any{"issuer": "https://id.example.test", "client_id": "app"})
	for _, m := range []module.Module{
		account.New(), appupdate.New(), audio.New(), biometric.New(), browser.New(), clipboard.New(),
		dialog.New(), env.New(), fs.New(), geolocation.New(), haptics.New(), httpfetch.New(), link.New(),
		llm.New(llm.Options{}), logfwd.New(), notification.New(), recorder.New(), review.New(), scanner.New(), share.New(),
		shortcutmod.New(), speech.New(), sqlx.New(), store.New(), systemtray.New(nil), template.New(), updater.New(), widget.New(),
	} {
		a.Module(m)
	}
	if err := a.mods.LoadAll(); err != nil {
		t.Fatalf("load the built-in modules: %v", err)
	}
	t.Cleanup(func() {
		a.mods.StopAll()
		a.mods.UnloadAll()
	})
}

func moduleAtDevice(a *App, topic string) bool {
	a.permMu.RLock()
	defer a.permMu.RUnlock()
	for _, g := range a.gated {
		if g.topic == topic {
			return g.atDevice
		}
	}
	return false
}

func TestRawSQLAnswersOnlyThePersonAtTheDevice(t *testing.T) {
	a, err := New(Options{URL: "scorix://app/index.html"})
	if err != nil {
		t.Fatal(err)
	}
	loadBuiltinModules(t, a)
	ana := kernel.Principal{Kind: kernel.User, ID: "ana"}
	token := kernel.WithAbilities(caller(context.Background(), kernel.ViaWebSocket, ana), []string{"*"})
	create := json.RawMessage(`{"sql":"CREATE TABLE IF NOT EXISTS t (x INTEGER)"}`)
	for _, name := range []string{"mod:sqlx:Exec", "mod:sqlx:Query", "mod:sqlx:Ping", "mod:sqlx:Stats"} {
		if _, err := a.reg.Invoke(token, name, create); fault.CodeOf(err) != fault.CodeDenied {
			t.Errorf("%s from a web caller holding every ability: %v, want denied", name, err)
		}
	}
	window := caller(context.Background(), kernel.ViaIPC, LocalPrincipal())
	if _, err := a.reg.Invoke(window, "mod:sqlx:Exec", create); err != nil {
		t.Fatalf("a window was refused mod:sqlx:Exec: %v", err)
	}
	if _, err := a.reg.Invoke(inProcess(context.Background()), "mod:sqlx:Query", json.RawMessage(`{"sql":"SELECT x FROM t"}`)); err != nil {
		t.Fatalf("an in-process call was refused mod:sqlx:Query: %v", err)
	}
}

func TestStoreWritesNeedTheirPermissionInTheCredentialsAbilities(t *testing.T) {
	a, err := New(Options{URL: "scorix://app/index.html"})
	if err != nil {
		t.Fatal(err)
	}
	loadBuiltinModules(t, a)
	ana := kernel.Principal{Kind: kernel.User, ID: "ana"}
	reader := kernel.WithAbilities(caller(context.Background(), kernel.ViaWebSocket, ana), []string{store.PermRead})
	set := json.RawMessage(`{"key":"k","value":"v"}`)
	if _, err := a.reg.Invoke(reader, "mod:store:Set", set); fault.CodeOf(err) != fault.CodeDenied {
		t.Errorf("mod:store:Set with only %s: %v, want denied", store.PermRead, err)
	}
	if _, err := a.reg.Invoke(reader, "mod:store:Keys", nil); err != nil {
		t.Errorf("mod:store:Keys with %s: %v", store.PermRead, err)
	}
	writer := kernel.WithAbilities(caller(context.Background(), kernel.ViaWebSocket, ana), []string{store.PermWrite})
	if _, err := a.reg.Invoke(writer, "mod:store:Set", set); err != nil {
		t.Errorf("mod:store:Set with %s: %v", store.PermWrite, err)
	}
}

func TestEveryBuiltinModuleMethodSaysWhoMayCallIt(t *testing.T) {
	a, err := New(Options{URL: "scorix://app/index.html"})
	if err != nil {
		t.Fatal(err)
	}
	loadBuiltinModules(t, a)
	a.permMu.RLock()
	gated := slices.Clone(a.gated)
	a.permMu.RUnlock()
	for _, g := range gated {
		a.mu.Lock()
		_, ruled := a.rules[g.topic]
		a.mu.Unlock()
		if !g.atDevice && !ruled {
			t.Errorf("%s is open to any web caller; expose it with AtDevice, Requires or Readonly", g.topic)
		}
	}
}
