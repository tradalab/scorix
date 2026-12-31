package runner

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func foregroundApp(t *testing.T, modules string) (string, *ProjectConfig) {
	t.Helper()
	dir := newNativeProject(t, nativeProto)
	yml := "name: example.com/demo\napp:\n  name: demo\n  identifier: com.example.demo\n" + modules
	writeTestFile(t, filepath.Join(dir, "scorix.yaml"), yml)
	var cfg ProjectConfig
	if err := yaml.Unmarshal([]byte(yml), &cfg); err != nil {
		t.Fatal(err)
	}
	return dir, &cfg
}

func TestTheForegroundModuleRegistersAndGetsItsClientOnlyWhenEnabled(t *testing.T) {
	ctx := context.Background()
	dir, _ := foregroundApp(t, "modules:\n  foreground:\n    enabled: true\n")
	if err := GenerateProto(ctx, GenerateProtoOptions{Dir: dir}); err != nil {
		t.Fatal(err)
	}
	if mods := readGenerated(t, dir, "internal/handler/modules.go"); !strings.Contains(mods, "a.DefaultModule(foreground.New())") ||
		!strings.Contains(mods, `"github.com/tradalab/scorix/module/foreground"`) {
		t.Errorf("modules.go does not register foreground:\n%s", mods)
	}
	ts := readGenerated(t, dir, "shell/api/modules.ts")
	for _, want := range []string{`"mod:foreground:Start"`, `"mod:foreground:Alert"`, "export interface ForegroundAlertRequest"} {
		if !strings.Contains(ts, want) {
			t.Errorf("modules.ts lacks %s", want)
		}
	}
	if err := GenerateProto(ctx, GenerateProtoOptions{Dir: dir, Check: true}); err != nil {
		t.Errorf("--check right after generate: %v", err)
	}

	writeTestFile(t, filepath.Join(dir, "scorix.yaml"), "name: example.com/demo\napp:\n  name: demo\n  identifier: com.example.demo\nmodules:\n  foreground:\n    enabled: false\n")
	if err := GenerateProto(ctx, GenerateProtoOptions{Dir: dir}); err != nil {
		t.Fatal(err)
	}
	if mods := readGenerated(t, dir, "internal/handler/modules.go"); strings.Contains(mods, "foreground") {
		t.Errorf("modules.go registers foreground while it is off:\n%s", mods)
	}
}

func TestTheForegroundServiceAndItsPermissionsReachTheManifestOnlyWithTheModuleOn(t *testing.T) {
	want := []string{
		"android.permission.FOREGROUND_SERVICE",
		"android.permission.FOREGROUND_SERVICE_CONNECTED_DEVICE",
		"android.permission.WAKE_LOCK",
		"android.permission.POST_NOTIFICATIONS",
		"android.permission.CHANGE_WIFI_STATE",
		"android.permission.CHANGE_WIFI_MULTICAST_STATE",
		"android.permission.ACCESS_WIFI_STATE",
	}
	for _, on := range []bool{true, false} {
		modules := "modules:\n  foreground:\n    enabled: false\n"
		if on {
			modules = "modules:\n  foreground:\n    enabled: true\n"
		}
		dir, cfg := foregroundApp(t, modules)
		names, err := enabledAndroidModules(dir, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(names, "scorix-foreground") != on {
			t.Fatalf("module on %v: Android modules %v", on, names)
		}
		android := filepath.Join(dir, "android")
		if err := copyAndroidModules(androidLibDir, android, names); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(filepath.Join(android, ".scorix", "modules", "scorix-foreground", "src", "main", "AndroidManifest.xml"))
		if !on {
			if !os.IsNotExist(err) {
				t.Errorf("module off: the foreground manifest is copied (%v)", err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		manifest := string(b)
		for _, p := range want {
			if !strings.Contains(manifest, `<uses-permission android:name="`+p+`" />`) {
				t.Errorf("the foreground manifest lacks %s", p)
			}
		}
		if !strings.Contains(manifest, `<service android:name="dev.scorix.ForegroundService" android:exported="false" android:foregroundServiceType="connectedDevice" />`) {
			t.Errorf("the foreground manifest lacks the connectedDevice service:\n%s", manifest)
		}
	}
	inv, err := readInventory(filepath.Join(androidLibDir, "manifest-inventory.json"))
	if err != nil {
		t.Fatal(err)
	}
	entry := inv.Modules["scorix-foreground"]
	for _, p := range want {
		if !slices.Contains(entry.Permissions, p) {
			t.Errorf("manifest-inventory.json: scorix-foreground lacks %s; run make inventory in mobile/android", p)
		}
	}
	if !slices.Contains(entry.Components, "service dev.scorix.ForegroundService") {
		t.Errorf("manifest-inventory.json: scorix-foreground components %v", entry.Components)
	}
}
