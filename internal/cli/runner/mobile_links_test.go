package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestDeepLinksBecomeVerifiedIntentFiltersOnTheLauncher(t *testing.T) {
	yml := "app:\n  name: demo\n  identifier: dev.demo.app\nandroid:\n  deep_links:\n" +
		"    - { host: demo.example.com, paths: [/share, /day] }\n" +
		"    - { host: \"*.demo.dev\", auto_verify: false }\n" +
		"    - { scheme: http, host: legacy.example.com }\n"
	got, err := androidManifestOf(t, yml, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`<activity android:name="dev.scorix.ScorixActivity">`,
		`<intent-filter android:autoVerify="true">`,
		`<data android:host="demo.example.com" />`,
		`<data android:pathPrefix="/share" />`,
		`<data android:pathPrefix="/day" />`,
		`<data android:host="*.demo.dev" />`,
		`<data android:scheme="http" />`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("manifest lacks %s:\n%s", want, got)
		}
	}
	if n := strings.Count(got, `android:autoVerify="true"`); n != 1 {
		t.Errorf("autoVerify on %d filters, want only the https one left on:\n%s", n, got)
	}
}

func TestDeepLinksRefuseWhatAndroidCannotMatch(t *testing.T) {
	for name, entry := range map[string]string{
		"custom scheme": "{ scheme: demo, host: x.example.com }",
		"no host":       "{ paths: [/x] }",
		"url as host":   "{ host: https://example.com }",
		"relative path": "{ host: example.com, paths: [share] }",
		"verified http": "{ scheme: http, host: example.com, auto_verify: true }",
	} {
		_, err := androidManifestOf(t, "app:\n  name: demo\nandroid:\n  deep_links:\n    - "+entry+"\n", "")
		if exitCode(err) != ExitUsage {
			t.Errorf("%s: err = %v, want a usage error", name, err)
		}
	}
}

func TestStaticShortcutsPointTheLauncherAtTheirXML(t *testing.T) {
	got, err := androidManifestOf(t, "app:\n  name: demo\n  identifier: dev.demo.app\nandroid:\n  shortcuts:\n    - { id: draw, label: Draw, route: /draw }\n", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, `<meta-data android:name="android.app.shortcuts" android:resource="@xml/scorix_shortcuts" />`) ||
		!strings.Contains(got, `<activity android:name="dev.scorix.ScorixActivity">`) {
		t.Errorf("manifest lacks the shortcuts meta-data on the launcher:\n%s", got)
	}
}

func TestStaticShortcutsWriteXMLPerBuildTypeAndLabels(t *testing.T) {
	dir := t.TempDir()
	shortcuts, err := androidShortcuts(&ProjectConfig{Android: &AndroidConfig{Shortcuts: []AndroidShortcut{
		{ID: "draw", Label: "Rút bài & xem", Icon: "ic_draw", Route: "/draw?x=1&y=2"},
		{ID: "start-focus", Label: "Start", Route: "/focus"},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := writeAndroidShortcuts(dir, "dev.demo.app", ".dev", ".MainActivity", shortcuts); err != nil {
		t.Fatal(err)
	}
	main := readGenerated(t, dir, ".scorix/shortcuts/main/res/xml/scorix_shortcuts.xml")
	for _, want := range []string{
		`android:shortcutId="draw" android:enabled="true" android:shortcutShortLabel="@string/scorix_shortcut_draw" android:icon="@drawable/ic_draw"`,
		`<intent android:action="dev.scorix.SHORTCUT" android:targetPackage="dev.demo.app" android:targetClass="dev.demo.app.MainActivity">`,
		`<extra android:name="dev.scorix.shortcut.route" android:value="/draw?x=1&amp;y=2" />`,
		`android:shortcutShortLabel="@string/scorix_shortcut_start_focus">`,
	} {
		if !strings.Contains(main, want) {
			t.Errorf("main shortcuts lack %s:\n%s", want, main)
		}
	}
	debug := readGenerated(t, dir, ".scorix/shortcuts/debug/res/xml/scorix_shortcuts.xml")
	if !strings.Contains(debug, `android:targetPackage="dev.demo.app.dev"`) {
		t.Errorf("debug shortcuts do not target the suffixed ID:\n%s", debug)
	}
	labels := readGenerated(t, dir, ".scorix/shortcuts/main/res/values/scorix_shortcuts.xml")
	if !strings.Contains(labels, `<string name="scorix_shortcut_draw">Rút bài &amp; xem</string>`) {
		t.Errorf("labels:\n%s", labels)
	}

	if err := writeAndroidShortcuts(dir, "dev.demo.app", "", ".MainActivity", shortcuts); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".scorix", "shortcuts", "debug")); !os.IsNotExist(err) {
		t.Errorf("no debug suffix still writes a debug copy: %v", err)
	}
	if err := writeAndroidShortcuts(dir, "", "", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".scorix", "shortcuts")); !os.IsNotExist(err) {
		t.Errorf("removing every shortcut leaves the old files: %v", err)
	}
}

func TestStaticShortcutsRefuseBadEntries(t *testing.T) {
	for name, s := range map[string][]AndroidShortcut{
		"no label":   {{ID: "a"}},
		"bad id":     {{ID: "a b", Label: "A"}},
		"duplicate":  {{ID: "a", Label: "A"}, {ID: "a", Label: "B"}},
		"icon path":  {{ID: "a", Label: "A", Icon: "res/ic.png"}},
		"route ref":  {{ID: "a", Label: "A", Route: "@string/home"}},
		"bad lang":   {{ID: "a", Label: "A", Labels: []WidgetLabel{{Lang: "Vietnamese", Text: "A"}}}},
		"empty lang": {{ID: "a", Label: "A", Labels: []WidgetLabel{{Lang: "vi", Text: ""}}}},
	} {
		if _, err := androidShortcuts(&ProjectConfig{Android: &AndroidConfig{Shortcuts: s}}); exitCode(err) != ExitUsage {
			t.Errorf("%s: err = %v, want a usage error", name, err)
		}
	}
}

func TestAShortcutLabelPerLanguageBecomesOneStringPerValuesFolder(t *testing.T) {
	var cfg ProjectConfig
	yml := "android:\n  shortcuts:\n    - { id: profile, route: /chart, label: { default: My chart, vi: Lá số của tôi, pt-BR: Meu mapa } }\n"
	if err := yaml.Unmarshal([]byte(yml), &cfg); err != nil {
		t.Fatal(err)
	}
	shortcuts, err := androidShortcuts(&cfg)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := writeAndroidShortcuts(dir, "dev.demo.app", "", ".MainActivity", shortcuts); err != nil {
		t.Fatal(err)
	}
	for file, want := range map[string]string{
		"values":        `<string name="scorix_shortcut_profile">My chart</string>`,
		"values-vi":     `<string name="scorix_shortcut_profile">Lá số của tôi</string>`,
		"values-pt-rBR": `<string name="scorix_shortcut_profile">Meu mapa</string>`,
	} {
		if got := readGenerated(t, dir, ".scorix/shortcuts/main/res/"+file+"/scorix_shortcuts.xml"); !strings.Contains(got, want) {
			t.Errorf("%s lacks %s:\n%s", file, want, got)
		}
	}
}

func TestBackgroundRefreshIsAMetaDataSwitchThatNeedsSomethingToRefresh(t *testing.T) {
	const meta = `<meta-data android:name="dev.scorix.backgroundRefresh" android:value="true" />`
	got, err := androidManifestOf(t, "app:\n  name: demo\nmodules:\n  notification:\n    enabled: true\nandroid:\n  background_refresh: true\n", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, meta) {
		t.Errorf("manifest lacks the switch:\n%s", got)
	}
	got, err = androidManifestOf(t, "app:\n  name: demo\nmodules:\n  notification:\n    enabled: true\n", "")
	if err != nil || strings.Contains(got, meta) {
		t.Errorf("unset: err %v, manifest:\n%s", err, got)
	}
	if _, err := androidManifestOf(t, "app:\n  name: demo\nandroid:\n  background_refresh: true\n", ""); exitCode(err) != ExitUsage {
		t.Errorf("with neither module: err = %v, want a usage error", err)
	}
}

func TestGradleAddsTheShortcutResourcesPerBuildType(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".scorix"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeAndroidGradle(dir, &BuildContext{Identifier: "com.example.demo", ProductName: "demo", Version: "1.0.0", cfg: &ProjectConfig{}}, nil); err != nil {
		t.Fatal(err)
	}
	got := readGenerated(t, dir, ".scorix/scorix.gradle")
	for _, want := range []string{
		`sourceSets.main.res.srcDirs += rootProject.file('.scorix/shortcuts/main/res')`,
		`sourceSets.debug.res.srcDirs += rootProject.file('.scorix/shortcuts/debug/res')`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("scorix.gradle lacks %s", want)
		}
	}
}
