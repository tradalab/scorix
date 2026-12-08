package runner

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

type fakeWix struct {
	path  string
	dir   string
	calls string
}

func newFakeWix(t *testing.T, version, installed, addBehavior string) fakeWix {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake wix is a shell script")
	}
	dir := t.TempDir()
	f := fakeWix{path: filepath.Join(dir, "wix"), dir: dir, calls: filepath.Join(dir, "calls")}
	if err := os.WriteFile(filepath.Join(dir, "installed"), []byte(installed), 0o600); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
echo "$*" >> "` + f.calls + `"
case "$1 $2" in
"--version ") echo "` + version + `" ;;
"extension list") cat "` + dir + `/installed" >&2 ;;
"extension add")
  case "` + addBehavior + `" in
  fail) echo "error WIX7015: you must accept the OSMF EULA" >&2; exit 1 ;;
  noop) ;;
  *) echo "$4" | tr '/' ' ' >> "` + dir + `/installed" ;;
  esac ;;
*) exit 2 ;;
esac
`
	if err := os.WriteFile(f.path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f fakeWix) adds(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile(f.calls)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if strings.HasPrefix(line, "extension add") {
			out = append(out, line)
		}
	}
	return out
}

func TestWixCLIVersionDropsBuildMetadataAndKeepsPrerelease(t *testing.T) {
	for in, want := range map[string]string{
		"7.0.0+41e11442b2ca\n":              "7.0.0",
		"v6.0.2":                            "6.0.2",
		"7.1.0-rc.1+abc":                    "7.1.0-rc.1",
		"warning: telemetry\n7.0.0+abc\n":   "7.0.0",
		"":                                  "",
		"wix: command line tool, no digits": "",
	} {
		if got := wixCLIVersion(in); got != want {
			t.Errorf("wixCLIVersion(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestInstalledWixExtensionsSkipsDamagedEntries(t *testing.T) {
	have := installedWixExtensions("WixToolset.UI.wixext 6.0.2\nWixToolset.Util.wixext 7.0.0 (damaged)\n\nWixToolset.UI.wixext 7.0.0\n")
	if !have["WixToolset.UI.wixext/6.0.2"] || !have["WixToolset.UI.wixext/7.0.0"] {
		t.Errorf("installed extensions not listed: %v", have)
	}
	if have["WixToolset.Util.wixext/7.0.0"] {
		t.Error("a damaged extension counts as installed")
	}
}

func TestEnsureWixExtensionsAddsOnlyTheOnesMissingAtTheCLIVersion(t *testing.T) {
	f := newFakeWix(t, "7.0.0+abc", "WixToolset.UI.wixext 6.0.2\nWixToolset.Util.wixext 7.0.0\n", "")
	var version string
	var err error
	captureStdout(t, func() { version, err = ensureWixExtensions(context.Background(), f.path) })
	if err != nil {
		t.Fatal(err)
	}
	if version != "7.0.0" {
		t.Errorf("version = %q, want 7.0.0", version)
	}
	if got := f.adds(t); len(got) != 1 || got[0] != "extension add -g WixToolset.UI.wixext/7.0.0" {
		t.Errorf("adds = %q, want only the UI extension at 7.0.0", got)
	}
}

func TestEnsureWixExtensionsWorksOfflineWhenBothArePresent(t *testing.T) {
	f := newFakeWix(t, "7.0.0", "WixToolset.UI.wixext 7.0.0\nWixToolset.Util.wixext 7.0.0\n", "fail")
	var err error
	captureStdout(t, func() { _, err = ensureWixExtensions(context.Background(), f.path) })
	if err != nil {
		t.Fatalf("both extensions present, yet: %v", err)
	}
	if got := f.adds(t); len(got) != 0 {
		t.Errorf("adds = %q, want none", got)
	}
}

func TestEnsureWixExtensionsReturnsTheWixErrorWithTheSetupSteps(t *testing.T) {
	f := newFakeWix(t, "7.0.0", "", "fail")
	var err error
	captureStdout(t, func() { _, err = ensureWixExtensions(context.Background(), f.path) })
	if err == nil {
		t.Fatal("a failing extension add was swallowed")
	}
	for _, want := range []string{"WixToolset.UI.wixext/7.0.0", "WIX7015", "wix eula accept wix7", "dotnet tool install --global wix"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
}

func TestEnsureWixExtensionsFailsWhenAddSucceedsButNothingLands(t *testing.T) {
	f := newFakeWix(t, "7.0.0", "", "noop")
	var err error
	captureStdout(t, func() { _, err = ensureWixExtensions(context.Background(), f.path) })
	if err == nil || !strings.Contains(err.Error(), "still lists no") {
		t.Fatalf("err = %v, want the still-missing extensions named", err)
	}
}

func TestEnsureWixExtensionsRejectsAVersionlessCLI(t *testing.T) {
	f := newFakeWix(t, "unknown", "", "")
	_, err := ensureWixExtensions(context.Background(), f.path)
	if err == nil || !strings.Contains(err.Error(), "not a version") {
		t.Fatalf("err = %v, want a not-a-version error", err)
	}
}

func TestDoctorWarnsWithTheExactAddCommandForMissingWixExtensions(t *testing.T) {
	f := newFakeWix(t, "7.0.0", "WixToolset.UI.wixext 6.0.2\n", "")
	res := &DoctorResult{}
	captureStdout(t, func() { checkWixExtensions(context.Background(), res, f.path) })
	if len(res.Checks) != 1 || res.Checks[0].Status != "warn" {
		t.Fatalf("checks = %+v, want one warning", res.Checks)
	}
	if want := "wix extension add -g WixToolset.UI.wixext/7.0.0 WixToolset.Util.wixext/7.0.0"; !strings.Contains(res.Checks[0].Hint, want) {
		t.Errorf("hint %q lacks %q", res.Checks[0].Hint, want)
	}
	if got := f.adds(t); len(got) != 0 {
		t.Errorf("doctor installed extensions: %q", got)
	}
}

func TestDoctorPassesWixExtensionsAtTheCLIVersion(t *testing.T) {
	f := newFakeWix(t, "7.0.0", "WixToolset.UI.wixext 7.0.0\nWixToolset.Util.wixext 7.0.0\n", "")
	res := &DoctorResult{}
	captureStdout(t, func() { checkWixExtensions(context.Background(), res, f.path) })
	if len(res.Checks) != 1 || res.Checks[0].Status != "ok" || res.Checks[0].Detail != "7.0.0" {
		t.Fatalf("checks = %+v, want ok at 7.0.0", res.Checks)
	}
}
