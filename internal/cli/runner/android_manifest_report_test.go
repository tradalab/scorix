package runner

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func reportFixture(t *testing.T, merged string, modules, yamlPerms []string) ManifestReport {
	t.Helper()
	m, err := parseManifest(filepath.Join("testdata", "manifest", merged))
	if err != nil {
		t.Fatal(err)
	}
	app, err := parseManifest(filepath.Join("testdata", "manifest", "app.xml"))
	if err != nil {
		t.Fatal(err)
	}
	inv, err := readInventory(filepath.Join(androidLibDir, "manifest-inventory.json"))
	if err != nil {
		t.Fatal(err)
	}
	return buildManifestReport("debug", m, app, inv, modules, yamlPerms)
}

func sourcesOf(r ManifestReport, perm string) []string {
	for _, p := range r.Permissions {
		if p.Name == perm {
			return p.Sources
		}
	}
	return nil
}

func TestManifestReportNamesTheSourceOfEachPermission(t *testing.T) {
	r := reportFixture(t, "merged-work.xml", []string{"scorix-biometric", "scorix-widget", "scorix-work"}, []string{"android.permission.INTERNET"})
	for perm, want := range map[string][]string{
		"android.permission.INTERNET":                                   {"app (android.permissions)"},
		"android.permission.USE_BIOMETRIC":                              {"biometric"},
		"android.permission.RECEIVE_BOOT_COMPLETED":                     {"widget", "work"},
		"android.permission.WAKE_LOCK":                                  {"work"},
		"android.permission.CAMERA":                                     {"app (manifest)"},
		"com.example.demo.dev.DYNAMIC_RECEIVER_NOT_EXPORTED_PERMISSION": {"work"},
	} {
		if got := sourcesOf(r, perm); !slices.Equal(got, want) {
			t.Errorf("%s: sources %v, want %v", perm, got, want)
		}
	}
	if !slices.Equal(r.Unknown, []string{"android.permission.READ_CONTACTS"}) {
		t.Errorf("unknown: %v", r.Unknown)
	}
	got := map[string]string{}
	for _, c := range r.Components {
		got[c.Kind+" "+c.Name] = c.Module
	}
	want := map[string]string{
		"provider dev.scorix.ShareProvider":                "core",
		"provider androidx.startup.InitializationProvider": "work",
		"service com.vendor.Tracker":                       "?",
	}
	if len(got) != len(want) {
		t.Errorf("components %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("component %s: module %q, want %q", k, got[k], v)
		}
	}
}

func TestManifestReportPrintsOneLinePerPermission(t *testing.T) {
	var b bytes.Buffer
	printManifestReport(&b, reportFixture(t, "merged-plain.xml", []string{"scorix-biometric"}, nil))
	out := b.String()
	if !regexp.MustCompile(`(?m)^permissions \(debug\):\n  USE_BIOMETRIC  biometric$`).MatchString(out) {
		t.Errorf("report:\n%s", out)
	}
	if !strings.Contains(out, "provider dev.scorix.ShareProvider   core") {
		t.Errorf("report lacks the library provider:\n%s", out)
	}
}

func TestUnknownPermissionWarnsErrorsOrIsIgnored(t *testing.T) {
	r := reportFixture(t, "merged-work.xml", []string{"scorix-biometric", "scorix-widget", "scorix-work"}, []string{"android.permission.INTERNET"})
	if err := checkManifestReport(r, "warn"); err != nil {
		t.Errorf("warn: %v", err)
	}
	if err := checkManifestReport(r, "off"); err != nil {
		t.Errorf("off: %v", err)
	}
	err := checkManifestReport(r, "error")
	var ee *ExitError
	if !errors.As(err, &ee) || ee.Kind != "unknown_permission" || !strings.Contains(err.Error(), "READ_CONTACTS") {
		t.Errorf("error: %v", err)
	}
	if err := checkManifestReport(reportFixture(t, "merged-plain.xml", []string{"scorix-biometric"}, nil), "error"); err != nil {
		t.Errorf("a manifest with only known permissions: %v", err)
	}
}

func TestWorkPermissionsAreUnknownWithoutTheWorkModule(t *testing.T) {
	r := reportFixture(t, "merged-work.xml", []string{"scorix-biometric", "scorix-widget"}, []string{"android.permission.INTERNET"})
	if !slices.Contains(r.Unknown, "android.permission.WAKE_LOCK") {
		t.Errorf("WAKE_LOCK is accounted for with the work module off: %v", r.Unknown)
	}
}

func TestAndroidPermissionsAndManifestCheckAreValidated(t *testing.T) {
	got, err := androidPermissions(&ProjectConfig{Android: &AndroidConfig{Permissions: []string{"INTERNET", "com.x.Y", "INTERNET"}}})
	if err != nil || !slices.Equal(got, []string{"android.permission.INTERNET", "com.x.Y"}) {
		t.Errorf("got %v, %v", got, err)
	}
	if _, err := androidPermissions(&ProjectConfig{Android: &AndroidConfig{Permissions: []string{"bad name"}}}); err == nil {
		t.Error("a permission with a space passes")
	}
	for mode, ok := range map[string]bool{"": true, "warn": true, "error": true, "off": true, "loud": false} {
		if _, err := androidManifestCheck(&ProjectConfig{Android: &AndroidConfig{ManifestCheck: mode}}); (err == nil) != ok {
			t.Errorf("manifest_check %q: %v", mode, err)
		}
	}
}

func TestTheVariantsOwnManifestCountsAsTheApps(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "app", "src", "main", "AndroidManifest.xml"), `<manifest xmlns:android="http://schemas.android.com/apk/res/android"><uses-permission android:name="android.permission.CAMERA" /></manifest>`)
	writeTestFile(t, filepath.Join(dir, "app", "src", "debug", "AndroidManifest.xml"), `<manifest xmlns:android="http://schemas.android.com/apk/res/android"><uses-permission android:name="android.permission.INTERNET" /></manifest>`)
	debug, err := appManifests(dir, "debug")
	if err != nil || !slices.Equal(debug.Permissions, []string{"android.permission.CAMERA", "android.permission.INTERNET"}) {
		t.Errorf("debug: %v, %v", debug.Permissions, err)
	}
	release, err := appManifests(dir, "release")
	if err != nil || !slices.Equal(release.Permissions, []string{"android.permission.CAMERA"}) {
		t.Errorf("release: %v, %v", release.Permissions, err)
	}
}

func TestMergedManifestIsFoundUnderEitherIntermediatesDir(t *testing.T) {
	dir := t.TempDir()
	want := filepath.Join(dir, "app", "build", "intermediates", "merged_manifest", "release", "processReleaseMainManifest", "AndroidManifest.xml")
	writeTestFile(t, want, "<manifest/>")
	if got, err := mergedManifestPath(dir, "release"); err != nil || got != want {
		t.Errorf("got %s, %v", got, err)
	}
	if _, err := mergedManifestPath(dir, "debug"); err == nil {
		t.Error("a missing debug manifest is found")
	}
	r := &ManifestReport{Variant: "release"}
	out := filepath.Join(dir, "report.json")
	if err := writeManifestReport(out, r); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(out); !strings.Contains(string(b), `"variant": "release"`) {
		t.Errorf("report file: %s", b)
	}
}

func TestDeviceModulesOwnTheirPermissions(t *testing.T) {
	r := reportFixture(t, "merged-work.xml", []string{"scorix-biometric", "scorix-scanner", "scorix-widget", "scorix-work"}, []string{"android.permission.INTERNET"})
	if got := sourcesOf(r, "android.permission.CAMERA"); !slices.Equal(got, []string{"scanner", "app (manifest)"}) {
		t.Errorf("CAMERA: %v", got)
	}
	inv, err := readInventory(filepath.Join(androidLibDir, "manifest-inventory.json"))
	if err != nil {
		t.Fatal(err)
	}
	for mod, perms := range map[string][]string{
		"scorix-scanner":   {"android.permission.CAMERA"},
		"scorix-location":  {"android.permission.ACCESS_COARSE_LOCATION", "android.permission.ACCESS_FINE_LOCATION"},
		"scorix-bluetooth": {"android.permission.BLUETOOTH", "android.permission.BLUETOOTH_CONNECT"},
	} {
		if got := inv.Modules[mod].Permissions; !slices.Equal(got, perms) {
			t.Errorf("%s: permissions %v, want %v", mod, got, perms)
		}
	}
}

func TestMissingMergedManifestWarnsUnlessTheCheckIsAnError(t *testing.T) {
	dir := t.TempDir()
	for mode, fails := range map[string]bool{"": false, "warn": false, "error": true} {
		bc := &BuildContext{Root: dir, cfg: &ProjectConfig{Android: &AndroidConfig{ManifestCheck: mode}}}
		r, err := androidManifestReport(dir, bc, false)
		if r != nil || (err != nil) != fails {
			t.Errorf("manifest_check %q: report %v, err %v", mode, r, err)
		}
	}
}
