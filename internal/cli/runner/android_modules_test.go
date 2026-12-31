package runner

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

var androidLibDir = filepath.Join("..", "..", "..", "mobile", "android")

func androidLibModules(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(androidLibDir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), "scorix-") {
			continue
		}
		if _, err := os.Stat(filepath.Join(androidLibDir, e.Name(), "build.gradle.kts")); err == nil {
			names = append(names, e.Name())
		}
	}
	return names
}

func TestEveryAndroidModuleHasAYamlSwitch(t *testing.T) {
	names := androidLibModules(t)
	if len(names) == 0 {
		t.Fatal("no scorix-* module in mobile/android")
	}
	for _, n := range names {
		if androidModules[n] == nil {
			t.Errorf("mobile/android/%s has no entry in androidModules, so sync never copies it", n)
		}
	}
	for n := range androidModules {
		if !slices.Contains(names, n) {
			t.Errorf("androidModules names %s, which mobile/android does not have", n)
		}
	}
	settings, err := os.ReadFile(filepath.Join(androidLibDir, "settings.gradle.kts"))
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		if !strings.Contains(string(settings), `":`+n+`"`) {
			t.Errorf("mobile/android/settings.gradle.kts does not include :%s, so CI never compiles it", n)
		}
	}
}

func TestEveryAndroidModuleDeclaresAndKeepsItsRegistrar(t *testing.T) {
	for _, n := range append(androidLibModules(t), "scorix") {
		short := strings.TrimPrefix(strings.TrimPrefix(n, "scorix"), "-")
		if short == "" {
			short = "core"
		}
		class := "dev.scorix." + short + ".Registrar"
		manifest, err := os.ReadFile(filepath.Join(androidLibDir, n, "src", "main", "AndroidManifest.xml"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(manifest), `android:name="dev.scorix.registrar.`+short+`" android:value="`+class+`"`) {
			t.Errorf("%s/src/main/AndroidManifest.xml does not name %s in its registrar meta-data", n, class)
		}
		rules, err := os.ReadFile(filepath.Join(androidLibDir, n, "consumer-rules.pro"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(rules), "-keep class "+class+" { <init>(); }") {
			t.Errorf("%s/consumer-rules.pro does not keep %s, so R8 strips it", n, class)
		}
		src := filepath.Join(androidLibDir, n, "src", "main", "kotlin", "dev", "scorix", short, "Registrar.kt")
		if _, err := os.Stat(src); err != nil {
			t.Errorf("%s has no registrar: %v", n, err)
		}
	}
}

func TestAndroidModulesFollowScorixYaml(t *testing.T) {
	for _, c := range []struct {
		mods map[string]bool
		cfg  *ProjectConfig
		want []string
	}{
		{nil, nil, nil},
		{map[string]bool{"notification": true}, &ProjectConfig{}, []string{"scorix-notification"}},
		{map[string]bool{"widget": true}, &ProjectConfig{}, nil},
		{map[string]bool{"widget": true, "geolocation": true, "bluetooth": true}, &ProjectConfig{Android: &AndroidConfig{Widgets: []AndroidWidget{{ID: "today"}}}}, []string{"scorix-bluetooth", "scorix-location", "scorix-widget"}},
		{map[string]bool{"foreground": true}, nil, []string{"scorix-foreground"}},
		{map[string]bool{"googlesignin": true}, nil, []string{"scorix-googlesignin"}},
		{map[string]bool{"review": true}, nil, []string{"scorix-play"}},
		{map[string]bool{"appupdate": true}, nil, []string{"scorix-play"}},
		{map[string]bool{"notification": true, "biometric": true, "scanner": true}, &ProjectConfig{Android: &AndroidConfig{BackgroundRefresh: true}}, []string{"scorix-biometric", "scorix-notification", "scorix-scanner", "scorix-work"}},
	} {
		if got := androidModulesFor(c.mods, c.cfg); !slices.Equal(got, c.want) {
			t.Errorf("modules %v: got %v, want %v", c.mods, got, c.want)
		}
	}
}

func TestSyncCopiesOnlyTheModulesTurnedOn(t *testing.T) {
	lib, dir := t.TempDir(), t.TempDir()
	for _, n := range []string{"scorix-play", "scorix-work"} {
		writeTestFile(t, filepath.Join(lib, n, "build.gradle.kts"), n)
	}
	writeTestFile(t, filepath.Join(dir, ".scorix", "modules", "scorix-work", "build.gradle.kts"), "stale")
	if err := copyAndroidModules(lib, dir, []string{"scorix-play"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".scorix", "modules", "scorix-play", "build.gradle.kts")); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".scorix", "modules", "scorix-work")); !os.IsNotExist(err) {
		t.Error("a module turned off stays in .scorix/modules")
	}
	if err := copyAndroidModules(lib, dir, []string{"scorix-nope"}); err == nil || !strings.Contains(err.Error(), "scorix-nope") {
		t.Errorf("a module the scorix in go.mod lacks: %v", err)
	}
}

func TestSettingsGradleIncludesTheHostAndEachModule(t *testing.T) {
	dir := t.TempDir()
	if err := writeAndroidSettings(dir, []string{"scorix-play"}); err != nil {
		t.Fatal(err)
	}
	got := readGenerated(t, dir, ".scorix/settings.gradle")
	for _, want := range []string{
		"include ':scorix'\nproject(':scorix').projectDir = new File(settingsDir, '.scorix/host')",
		"include ':scorix-play'\nproject(':scorix-play').projectDir = new File(settingsDir, '.scorix/modules/scorix-play')",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("settings.gradle lacks %q:\n%s", want, got)
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, ".scorix"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeAndroidGradle(dir, &BuildContext{Identifier: "com.example.demo", ProductName: "demo", Version: "1.0.0", cfg: &ProjectConfig{}}, []string{"scorix-play"}); err != nil {
		t.Fatal(err)
	}
	if g := readGenerated(t, dir, ".scorix/scorix.gradle"); !strings.Contains(g, "implementation project(':scorix-play')") {
		t.Errorf("scorix.gradle does not depend on the module:\n%s", g)
	}
}

func TestSyncWarnsWithTheLineWhenSettingsDoesNotApplyIt(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "settings.gradle.kts"), "include(\":app\")\ninclude(\":scorix\")\n")
	w := androidSettingsWarning(dir, []string{"scorix-work"})
	if !strings.Contains(w, androidSettingsLine) || !strings.Contains(w, "scorix-work") {
		t.Errorf("warning: %q", w)
	}
	dir = t.TempDir()
	if err := writeTemplateFS("static/mobile/android", dir, map[string]any{"Name": "demo"}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "settings.gradle.kts"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), androidSettingsLine) {
		t.Errorf("init does not write %s:\n%s", androidSettingsLine, b)
	}
	if w := androidSettingsWarning(dir, nil); w != "" {
		t.Errorf("warns for a new app: %q", w)
	}
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

var gradleDependencyRe = regexp.MustCompile(`(?m)^\s*implementation\("([^"]+)"\)`)

func TestManifestInventoryMatchesEachModule(t *testing.T) {
	inv, err := readInventory(filepath.Join(androidLibDir, "manifest-inventory.json"))
	if err != nil {
		t.Fatal(err)
	}
	names := append(androidLibModules(t), "scorix")
	for n := range inv.Modules {
		if !slices.Contains(names, n) {
			t.Errorf("manifest-inventory.json lists %s, which mobile/android does not have", n)
		}
	}
	for _, n := range names {
		entry, ok := inv.Modules[n]
		if !ok {
			t.Errorf("manifest-inventory.json has no %s; run make inventory in mobile/android", n)
			continue
		}
		gradle, err := os.ReadFile(filepath.Join(androidLibDir, n, "build.gradle.kts"))
		if err != nil {
			t.Fatal(err)
		}
		var deps []string
		for _, m := range gradleDependencyRe.FindAllStringSubmatch(string(gradle), -1) {
			deps = append(deps, m[1])
		}
		slices.Sort(deps)
		if !slices.Equal(deps, entry.Dependencies) {
			t.Errorf("%s depends on %v but the inventory was made from %v; run make inventory in mobile/android and check what the change adds to the manifest", n, deps, entry.Dependencies)
		}
		own, err := parseManifest(filepath.Join(androidLibDir, n, "src", "main", "AndroidManifest.xml"))
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range own.Permissions {
			if !slices.Contains(entry.Permissions, p) {
				t.Errorf("%s declares %s, which its inventory entry lacks", n, p)
			}
		}
		for _, c := range own.Components {
			if !slices.Contains(entry.Components, c) {
				t.Errorf("%s declares %s, which its inventory entry lacks", n, c)
			}
		}
		if len(deps) == 0 && (!slices.Equal(own.Permissions, entry.Permissions) || !slices.Equal(own.Components, entry.Components)) {
			t.Errorf("%s pulls in no library, so its inventory entry must match its manifest: manifest %v %v, inventory %v %v; run make inventory in mobile/android", n, own.Permissions, own.Components, entry.Permissions, entry.Components)
		}
		for _, r := range entry.Removed {
			if r.Name == "" || strings.TrimSpace(r.Reason) == "" {
				t.Errorf("%s removes %q without a reason", n, r.Name)
			}
		}
	}
}

func TestWidgetModuleWithoutWidgetsWarns(t *testing.T) {
	on := map[string]bool{"widget": true}
	if w := androidWidgetWarning(on, &ProjectConfig{}); !strings.Contains(w, "android.widgets is empty") {
		t.Errorf("no warning: %q", w)
	}
	if w := androidWidgetWarning(on, &ProjectConfig{Android: &AndroidConfig{Widgets: []AndroidWidget{{ID: "today"}}}}); w != "" {
		t.Errorf("warning with a widget: %q", w)
	}
	if w := androidWidgetWarning(map[string]bool{}, nil); w != "" {
		t.Errorf("warning with the module off: %q", w)
	}
}
