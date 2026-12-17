package app

import (
	"context"
	"strings"
	"testing"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
)

func TestEveryCoreCommandWithNoPermissionIsSafeForATokenCaller(t *testing.T) {
	a, err := New(Options{URL: "scorix://app/index.html"})
	if err != nil {
		t.Fatal(err)
	}
	loadBuiltinModules(t, a)
	callerWindow := func(name string) bool { return strings.HasPrefix(name, "win:") }
	for _, name := range a.reg.Names() {
		if !scorixOwn(name) {
			continue
		}
		rule := a.ruleOf(name)
		switch {
		case rule.Permission != "":
		case rule.Effect == kernel.EffectReadonly:
		case deviceCommands[name]:
		case moduleAtDevice(a, name):
		case callerWindow(name):
		default:
			t.Errorf("%s names no permission, so a token's abilities do not limit it, and it is neither readonly, device-only nor bound to the caller's window", name)
		}
	}
}

func TestADeviceCommandRefusesAWebCaller(t *testing.T) {
	a, err := New(Options{URL: "scorix://app/index.html"})
	if err != nil {
		t.Fatal(err)
	}
	ana := kernel.Principal{Kind: kernel.User, ID: "ana"}
	token := kernel.WithAbilities(caller(context.Background(), kernel.ViaWebSocket, ana), []string{"*"})
	for name := range deviceCommands {
		if !a.reg.Has(name) {
			continue
		}
		if _, err := a.reg.Invoke(token, name, nil); fault.CodeOf(err) != fault.CodeDenied {
			t.Errorf("%s over the web: %v, want denied", name, err)
		}
	}
	window := caller(context.Background(), kernel.ViaIPC, LocalPrincipal())
	if _, err := a.reg.Invoke(window, "sys:mcp:status", nil); err != nil {
		t.Fatalf("a window was refused sys:mcp:status: %v", err)
	}
}
