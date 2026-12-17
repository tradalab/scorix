package app

import (
	"testing"

	"github.com/tradalab/scorix/internal/apptest"
)

func TestLoadingTheAppPackageFillsNoTestHook(t *testing.T) {
	if apptest.Invoke != nil || apptest.StopModules != nil || apptest.RunCLI != nil {
		t.Fatal("package app filled internal/apptest on its own; only InstallTestHooks may")
	}
	InstallTestHooks()
	if apptest.Invoke == nil || apptest.Names == nil {
		t.Fatal("InstallTestHooks left a hook empty")
	}
}
