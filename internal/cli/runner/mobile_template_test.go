package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAndroidThemeFollowsTheSystem(t *testing.T) {
	dir := t.TempDir()
	if err := writeTemplateFS("static/mobile/android", dir, map[string]any{"Name": "demo"}); err != nil {
		t.Fatal(err)
	}
	manifest, err := os.ReadFile(filepath.Join(dir, "app", "src", "main", "AndroidManifest.xml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(manifest), `android:theme="@style/Theme.Scorix"`) {
		t.Fatal("the manifest does not use Theme.Scorix")
	}
	host := filepath.Join("..", "..", "..", "mobile", "android", "scorix", "src", "main", "res")
	for variant, parent := range map[string]string{"values": "Theme.Material.Light.NoActionBar", "values-night": "Theme.Material.NoActionBar"} {
		b, err := os.ReadFile(filepath.Join(host, variant, "themes.xml"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), `name="Theme.Scorix"`) || !strings.Contains(string(b), parent) {
			t.Fatalf("%s/themes.xml: %s", variant, b)
		}
	}
}

func TestAndroidGradleIsGenerated(t *testing.T) {
	dir := t.TempDir()
	if err := writeTemplateFS("static/mobile/android", dir, map[string]any{"Name": "demo"}); err != nil {
		t.Fatal(err)
	}
	app, err := os.ReadFile(filepath.Join(dir, "app", "build.gradle.kts"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(app), `apply(from = rootProject.file(".scorix/scorix.gradle"))`) {
		t.Fatalf("app/build.gradle.kts does not apply scorix.gradle:\n%s", app)
	}
	manifest, err := os.ReadFile(filepath.Join(dir, "app", "src", "main", "AndroidManifest.xml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(manifest), `android:label="${appLabel}"`) {
		t.Error("the manifest label is not the build type's placeholder")
	}

	empty := ""
	for _, c := range []struct {
		cfg     *ProjectConfig
		want    []string
		wantNot []string
	}{
		{&ProjectConfig{}, []string{
			`applicationId = 'com.example.demo'`,
			`versionCode = 2003004`,
			`versionName = '2.3.4'`,
			`manifestPlaceholders = [appLabel: 'It\'s \\ $demo']`,
			`applicationIdSuffix = '.dev'`,
			`manifestPlaceholders = [appLabel: 'Dev It\'s \\ $demo']`,
		}, nil},
		{&ProjectConfig{Android: &AndroidConfig{DebugIDSuffix: &empty}}, []string{`applicationId = 'com.example.demo'`}, []string{"applicationIdSuffix", "Dev "}},
	} {
		if err := os.MkdirAll(filepath.Join(dir, ".scorix"), 0o755); err != nil {
			t.Fatal(err)
		}
		bc := &BuildContext{Identifier: "com.example.demo", ProductName: `It's \ $demo`, Version: "2.3.4", cfg: c.cfg}
		if err := writeAndroidGradle(dir, bc, nil); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(filepath.Join(dir, ".scorix", "scorix.gradle"))
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range c.want {
			if !strings.Contains(string(b), w) {
				t.Errorf("scorix.gradle lacks %s", w)
			}
		}
		for _, w := range c.wantNot {
			if strings.Contains(string(b), w) {
				t.Errorf("scorix.gradle has %s", w)
			}
		}
	}
}

const aliasManifest = `<manifest xmlns:android="http://schemas.android.com/apk/res/android"><application>
<activity android:name=".MainActivity" android:exported="false" />
<activity-alias android:name="dev.scorix.ScorixActivity" android:targetActivity=".MainActivity" android:exported="true">
<intent-filter><action android:name="android.intent.action.MAIN" /><category android:name="android.intent.category.LAUNCHER" /></intent-filter>
</activity-alias></application></manifest>`

func androidManifestOf(t *testing.T, yaml, appManifest string) (string, error) {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "android")
	if appManifest == "" {
		if err := writeTemplateFS("static/mobile/android", dir, map[string]any{"Name": "demo"}); err != nil {
			t.Fatal(err)
		}
	} else if err := os.MkdirAll(filepath.Join(dir, "app", "src", "main"), 0o755); err != nil {
		t.Fatal(err)
	} else if err := os.WriteFile(filepath.Join(dir, "app", "src", "main", "AndroidManifest.xml"), []byte(appManifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, ".scorix"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "scorix.yaml"), []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadProjectConfig(filepath.Join(root, "scorix.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := writeAndroidManifest(dir, &BuildContext{Root: root, cfg: cfg}); err != nil {
		return "", err
	}
	return readGenerated(t, dir, ".scorix/AndroidManifest.xml"), nil
}

func TestAndroidManifestFollowsScorixYaml(t *testing.T) {
	for _, c := range []struct {
		yaml, appManifest string
		want, wantNot     []string
	}{
		{"app:\n  name: demo\n  protocols: [demo, demo-auth]\nmodules:\n  notification:\n    enabled: true\n", "",
			[]string{`<activity android:name="dev.scorix.ScorixActivity">`, `<data android:scheme="demo" />`, `<data android:scheme="demo-auth" />`}, []string{"uses-permission"}},
		{"app:\n  name: demo\n  protocols: [demo]\n", aliasManifest,
			[]string{`<activity-alias android:name="dev.scorix.ScorixActivity">`, "</activity-alias>"}, []string{"<activity "}},
		{"app:\n  name: demo\n", "", nil, []string{"POST_NOTIFICATIONS", "RECEIVE_BOOT_COMPLETED", "<application>"}},
		{"app:\n  name: demo\nmodules:\n  notification:\n    enabled: true\n", "",
			nil, []string{"uses-permission", "NotificationAlarm", "<application>"}},
		{"app:\n  name: demo\nandroid:\n  permissions: [INTERNET, com.example.demo.C2D, INTERNET]\n", "",
			[]string{`<uses-permission android:name="android.permission.INTERNET" />`, `<uses-permission android:name="com.example.demo.C2D" />`}, []string{"<application>"}},
		{"app:\n  name: demo\nmodules:\n  widget:\n    enabled: true\nandroid:\n  widgets:\n    - { id: today, label: Hôm nay & mai }\n    - { id: month_grid, label: Tháng, layout: grid }\n", "",
			[]string{
				`<receiver android:name="dev.scorix.app.TodayWidget" android:label="Hôm nay &amp; mai"`,
				`<receiver android:name="dev.scorix.app.MonthGridWidget"`,
				"@xml/scorix_widget_month_grid",
				`android:name="dev.scorix.widget.layout" android:value="grid"`,
			}, []string{"uses-permission", "NotificationAlarm"}},
	} {
		got, err := androidManifestOf(t, c.yaml, c.appManifest)
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range c.want {
			if !strings.Contains(got, w) {
				t.Errorf("manifest lacks %s:\n%s", w, got)
			}
		}
		for _, w := range c.wantNot {
			if strings.Contains(got, w) {
				t.Errorf("manifest has %s:\n%s", w, got)
			}
		}
	}
}

func TestAndroidManifestRefusesABadScheme(t *testing.T) {
	for _, scheme := range []string{"MyApp", "https"} {
		if _, err := androidManifestOf(t, "app:\n  name: demo\n  protocols: ["+scheme+"]\n", ""); err == nil || !strings.Contains(err.Error(), scheme) {
			t.Errorf("%s: got %v", scheme, err)
		}
	}
}

func TestAndroidWidgetsAreWritten(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "android")
	stale := filepath.Join(dir, ".scorix", "widgets", "res", "xml", "scorix_widget_gone.xml")
	if err := os.MkdirAll(filepath.Dir(stale), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stale, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "today.png"), append(pngSignature, "today"...), 0o644); err != nil {
		t.Fatal(err)
	}
	widgets, err := androidWidgets(root, &ProjectConfig{Android: &AndroidConfig{Widgets: []AndroidWidget{
		{ID: "today", Label: "Today", Preview: "today.png"}, {ID: "month", Label: "Month", Layout: "grid"}, {ID: "hour", Label: "Hour", Size: "2x1"}, {ID: "clock", Label: "Clock", Layout: "clock", Size: "4x2"},
	}}}, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeAndroidWidgets(dir, widgets); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Error("a widget gone from scorix.yaml kept its info file")
	}
	if got := readGenerated(t, dir, ".scorix/widgets/res/drawable-nodpi/scorix_widget_preview_today.png"); got != string(pngSignature)+"today" {
		t.Errorf("the today preview was copied as %q", got)
	}
	if got := readGenerated(t, dir, ".scorix/widgets/res/xml/scorix_widget_today.xml"); strings.Contains(got, "previewLayout") {
		t.Errorf("a widget with a preview image keeps previewLayout, which wins over it from Android 12:\n%s", got)
	}
	kt := readGenerated(t, dir, ".scorix/widgets/kotlin/dev/scorix/app/ScorixWidgets.kt")
	for _, w := range []string{"class TodayWidget : dev.scorix.ScorixWidget()", "class MonthWidget", "class HourWidget", "class ClockWidget"} {
		if !strings.Contains(kt, w) {
			t.Errorf("ScorixWidgets.kt lacks %s:\n%s", w, kt)
		}
	}
	for file, want := range map[string][]string{
		"today": {`android:initialLayout="@layout/scorix_widget_card"`, `android:previewImage="@drawable/scorix_widget_preview_today"`, `android:minWidth="110dp"`, `android:targetCellWidth="2"`},
		"month": {`android:previewLayout="@layout/scorix_widget_grid"`, `android:minWidth="250dp"`, `android:minResizeWidth="180dp"`},
		"hour":  {`android:minHeight="40dp"`, `android:targetCellHeight="1"`},
		"clock": {`@layout/scorix_widget_clock"`, `android:minWidth="250dp"`, `android:minResizeWidth="40dp"`},
	} {
		got := readGenerated(t, dir, ".scorix/widgets/res/xml/scorix_widget_"+file+".xml")
		for _, w := range want {
			if !strings.Contains(got, w) {
				t.Errorf("scorix_widget_%s.xml lacks %s:\n%s", file, w, got)
			}
		}
	}
}

func TestAndroidWidgetsRefuseABadEntry(t *testing.T) {
	for name, c := range map[string]struct {
		widgets []AndroidWidget
		on      bool
		want    string
	}{
		"module off": {[]AndroidWidget{{ID: "today", Label: "Today"}}, false, "module is off"},
		"none":       {nil, true, "declares none"},
		"bad id":     {[]AndroidWidget{{ID: "Today", Label: "Today"}}, true, `"Today"`},
		"twice":      {[]AndroidWidget{{ID: "a", Label: "A"}, {ID: "a", Label: "B"}}, true, "unique"},
		"same class": {[]AndroidWidget{{ID: "a_b", Label: "A"}, {ID: "a__b", Label: "B"}}, true, "unique"},
		"no label":   {[]AndroidWidget{{ID: "a"}}, true, "label"},
		"layout":     {[]AndroidWidget{{ID: "a", Label: "A", Layout: "list"}}, true, `"list"`},
		"size":       {[]AndroidWidget{{ID: "a", Label: "A", Size: "9x9"}}, true, `"9x9"`},
		"preview":    {[]AndroidWidget{{ID: "a", Label: "A", Preview: "missing.png"}}, true, `"missing.png"`},
		"not a png":  {[]AndroidWidget{{ID: "a", Label: "A", Preview: "fake.png"}}, true, `"fake.png"`},
	} {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "fake.png"), []byte("png"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := androidWidgets(root, &ProjectConfig{Android: &AndroidConfig{Widgets: c.widgets}}, c.on)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want it to mention %s", name, err, c.want)
		}
	}
}
