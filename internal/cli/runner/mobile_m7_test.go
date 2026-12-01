package runner

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestWidgetLabelIsTextOrAMapOfLanguages(t *testing.T) {
	var cfg AndroidConfig
	src := "widgets:\n  - { id: a, label: Today }\n  - id: b\n    label: { en: Today, vi: Hôm nay }\n  - id: c\n    layout: grid\n    label: { vi: Tháng, default: Month }\n"
	if err := yaml.Unmarshal([]byte(src), &cfg); err != nil {
		t.Fatal(err)
	}
	w := cfg.Widgets
	if w[0].Label != "Today" || w[0].Labels != nil {
		t.Errorf("plain label = %+v", w[0])
	}
	if w[1].Label != "Today" || len(w[1].Labels) != 2 || w[1].Labels[1] != (WidgetLabel{Lang: "vi", Text: "Hôm nay"}) {
		t.Errorf("a map without default takes its first entry: %+v", w[1])
	}
	if w[2].Label != "Month" || w[2].Layout != "grid" {
		t.Errorf("the default key is the label, and the other fields still decode: %+v", w[2])
	}
	if err := yaml.Unmarshal([]byte("widgets:\n  - { id: a, label: [x] }\n"), &cfg); err == nil || !strings.Contains(err.Error(), "map of language") {
		t.Errorf("a list label: err = %v", err)
	}
}

func TestWidgetLabelsWriteAStringsFilePerLanguage(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "android")
	widgets, err := androidWidgets(root, &ProjectConfig{Android: &AndroidConfig{Widgets: []AndroidWidget{
		{ID: "today", Label: "Today's", Labels: []WidgetLabel{{Lang: "en", Text: "Today's"}, {Lang: "vi", Text: "Hôm nay & mai"}, {Lang: "pt-BR", Text: "@Hoje"}}},
		{ID: "plain", Label: "Plain"},
	}}}, true)
	if err != nil {
		t.Fatal(err)
	}
	if widgets[0].Label != "@string/scorix_widget_label_today" || widgets[1].Label != "Plain" {
		t.Fatalf("labels = %q, %q", widgets[0].Label, widgets[1].Label)
	}
	if err := writeAndroidWidgets(dir, widgets); err != nil {
		t.Fatal(err)
	}
	for file, want := range map[string]string{
		"values":        `<string name="scorix_widget_label_today">Today\&#39;s</string>`,
		"values-en":     `<string name="scorix_widget_label_today">Today\&#39;s</string>`,
		"values-vi":     `<string name="scorix_widget_label_today">Hôm nay &amp; mai</string>`,
		"values-pt-rBR": `<string name="scorix_widget_label_today">\@Hoje</string>`,
	} {
		got := readGenerated(t, dir, ".scorix/widgets/res/"+file+"/scorix_widget_labels.xml")
		if !strings.Contains(got, want) {
			t.Errorf("%s lacks %s:\n%s", file, want, got)
		}
		if strings.Contains(got, "plain") {
			t.Errorf("%s names a widget with a plain label:\n%s", file, got)
		}
	}
}

func TestWidgetLabelsRefuseABadLanguage(t *testing.T) {
	for name, l := range map[string]WidgetLabel{
		"code":  {Lang: "Vietnamese", Text: "x"},
		"empty": {Lang: "vi", Text: ""},
	} {
		_, err := androidWidgets(t.TempDir(), &ProjectConfig{Android: &AndroidConfig{Widgets: []AndroidWidget{
			{ID: "a", Label: "A", Labels: []WidgetLabel{l}},
		}}}, true)
		if exitCode(err) != ExitUsage {
			t.Errorf("%s: err = %v, want a usage error", name, err)
		}
	}
}

func TestAndroidManifestCarriesTheMediaGestureSwitchOnlyWhenOff(t *testing.T) {
	const meta = `<meta-data android:name="dev.scorix.media.requiresUserGesture" android:value="false" />`
	for yml, want := range map[string]bool{
		"app:\n  name: demo\n": false,
		"app:\n  name: demo\nandroid:\n  media_playback_requires_user_gesture: true\n":  false,
		"app:\n  name: demo\nandroid:\n  media_playback_requires_user_gesture: false\n": true,
	} {
		got, err := androidManifestOf(t, yml, "")
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(got, meta) != want || strings.Contains(got, "<application>") != want {
			t.Errorf("%q: manifest has the switch = %v, want %v:\n%s", yml, !want, want, got)
		}
	}
}

func TestInstallBuildsForTheDevicesABIUnlessAsked(t *testing.T) {
	pixel := DeviceRecord{ABI: "arm64-v8a"}
	if got := deviceABIs(nil, pixel); len(got) != 1 || got[0] != "arm64-v8a" {
		t.Errorf("no --abi: %v", got)
	}
	if got := deviceABIs([]string{"x86_64"}, pixel); len(got) != 1 || got[0] != "x86_64" {
		t.Errorf("--abi x86_64: %v", got)
	}
	if got := deviceABIs(nil, DeviceRecord{ABI: "mips"}); got != nil {
		t.Errorf("an unknown device ABI keeps the default list: %v", got)
	}
}

func TestInstallWithNoDeviceSaysHowToConnectOne(t *testing.T) {
	tempDevices(t)
	adb := &fakeADB{replies: map[string]any{"devices": "List of devices attached\n\n"}}
	old := systemADB
	systemADB = func() (adbFunc, error) { return adb.run, nil }
	t.Cleanup(func() { systemADB = old })
	err := MobileInstall(context.Background(), MobileOptions{Platform: "android", Dir: t.TempDir()})
	if exitCode(err) != ExitMissing || !strings.Contains(err.Error(), "device pair") {
		t.Fatalf("err = %v, want missing_prerequisite naming device pair", err)
	}
}

func TestInstallTwoDevicesAsksWhich(t *testing.T) {
	tempDevices(t)
	adb := &fakeADB{replies: map[string]any{"devices": "List of devices attached\nA1\tdevice\n10.0.0.5:44001\tdevice\n"}}
	old := systemADB
	systemADB = func() (adbFunc, error) { return adb.run, nil }
	t.Cleanup(func() { systemADB = old })
	err := MobileInstall(context.Background(), MobileOptions{Platform: "android", Dir: t.TempDir()})
	if exitCode(err) != ExitUsage || !strings.Contains(err.Error(), "-s <serial>") {
		t.Fatalf("err = %v, want a usage error asking for -s", err)
	}
}
