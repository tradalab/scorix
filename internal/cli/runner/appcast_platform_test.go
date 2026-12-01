package runner

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEveryCollectedInstallerHasAPlatform(t *testing.T) {
	for _, name := range []string{
		"App-1.2.3-windows-amd64.msi", "App-1.2.3-setup.exe", "App-1.2.3-macos-universal.dmg",
		"App-1.2.3-linux-amd64.AppImage", "app_1.2.3_amd64.deb", "APP-1.2.3-SETUP.EXE",
	} {
		if installerFormat(name) == "" {
			t.Errorf("%s has no installer format", name)
		}
		if keys := platformKeysForArtifact(name); len(keys) == 0 {
			t.Errorf("%s is collected as an installer but maps to no platform", name)
		}
	}
}

func TestAnExeThatIsNotAnInstallerIsNotCollected(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"App.exe", "App-1.2.3-setup.exe", "notes.txt"} {
		if err := os.WriteFile(filepath.Join(dir, n), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	files, err := listInstallers(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || filepath.Base(files[0]) != "App-1.2.3-setup.exe" {
		t.Fatalf("collected %v", files)
	}
}

func appcastProject(t *testing.T, artifacts ...string) map[string]platformArtifact {
	t.Helper()
	root := t.TempDir()
	yaml := "name: example.com/app\napp:\n  name: App\n  version: 1.2.3\npackage:\n  update:\n    appcast: true\n    checksums: true\n    elevate: true\n"
	if err := os.WriteFile(filepath.Join(root, "scorix.yaml"), []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	art := filepath.Join(root, "artifacts")
	if err := os.MkdirAll(art, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, n := range artifacts {
		if err := os.WriteFile(filepath.Join(art, n), []byte(n), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	captureStdout(t, func() {
		if err := appcast(context.Background(), AppcastOptions{Dir: root, BaseURLs: []string{"https://cdn/app/1.2.3"}}, &AppcastResult{}); err != nil {
			t.Fatal(err)
		}
	})
	raw, err := os.ReadFile(filepath.Join(art, "appcast.json"))
	if err != nil {
		t.Fatal(err)
	}
	var ac staticAppcast
	if err := json.Unmarshal(raw, &ac); err != nil {
		t.Fatal(err)
	}
	sums, _ := os.ReadFile(filepath.Join(art, "SHA256SUMS"))
	for _, n := range artifacts {
		if !strings.Contains(string(sums), n) {
			t.Errorf("SHA256SUMS lacks %s", n)
		}
	}
	return ac.Platforms
}

func TestEveryFormatOfAPlatformGetsItsOwnEntry(t *testing.T) {
	p := appcastProject(t,
		"App-1.2.3-windows-amd64.msi", "App-1.2.3-setup.exe",
		"App-1.2.3-linux-amd64.AppImage", "app_1.2.3_amd64.deb")

	want := map[string]string{
		"windows-amd64":        "App-1.2.3-windows-amd64.msi",
		"windows-amd64.msi":    "App-1.2.3-windows-amd64.msi",
		"windows-amd64.nsis":   "App-1.2.3-setup.exe",
		"linux-amd64":          "App-1.2.3-linux-amd64.AppImage",
		"linux-amd64.appimage": "App-1.2.3-linux-amd64.AppImage",
		"linux-amd64.deb":      "app_1.2.3_amd64.deb",
	}
	for key, file := range want {
		e, ok := p[key]
		if !ok || len(e.URLs) != 1 || e.URLs[0] != "https://cdn/app/1.2.3/"+file {
			t.Errorf("%s = %+v, want %s", key, e, file)
		}
	}
	if len(p) != len(want) {
		t.Errorf("entries %d, want %d: %v", len(p), len(want), p)
	}
	if p["linux-amd64.deb"].Format != "deb" || p["linux-amd64"].Format != "appimage" {
		t.Errorf("format not recorded: %+v", p)
	}
	if !p["windows-amd64.nsis"].WithElevatedTask || p["linux-amd64.deb"].WithElevatedTask {
		t.Error("elevation follows the platform, not the format")
	}
}

func TestADebOnlyBuildLeavesThePlainKeyToClientsThatCanSelfInstall(t *testing.T) {
	p := appcastProject(t, "app_1.2.3_amd64.deb")
	if _, ok := p["linux-amd64"]; ok {
		t.Fatal("a .deb became the default entry, which an old AppImage client would download and try to run")
	}
	if _, ok := p["linux-amd64.deb"]; !ok {
		t.Fatalf("no .deb entry: %v", p)
	}
}

func TestNsisIsTheWindowsDefaultOnlyWithoutAnMsi(t *testing.T) {
	p := appcastProject(t, "App-1.2.3-setup.exe")
	if p["windows-amd64"].Format != "nsis" {
		t.Fatalf("windows-amd64 = %+v", p["windows-amd64"])
	}
}

func TestTheManifestCarriesRolloutCriticalAndEverySignature(t *testing.T) {
	_, main, _ := ed25519.GenerateKey(nil)
	_, next, _ := ed25519.GenerateKey(nil)
	t.Setenv("SCORIX_TEST_MAIN", base64.StdEncoding.EncodeToString(main))
	t.Setenv("SCORIX_TEST_NEXT", base64.StdEncoding.EncodeToString(next))
	root := t.TempDir()
	yaml := "name: example.com/app\napp:\n  name: App\n  version: 1.2.3\npackage:\n  update:\n    appcast: true\n" +
		"    sign_key_env: SCORIX_TEST_MAIN\n    sign_key_envs: [SCORIX_TEST_NEXT]\n" +
		"    minimum_version: 1.1.0\n    critical: true\n    phased_rollout_hours: 72\n"
	if err := os.WriteFile(filepath.Join(root, "scorix.yaml"), []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	art := filepath.Join(root, "artifacts")
	_ = os.MkdirAll(art, 0o755)
	payload := []byte("msi bytes")
	if err := os.WriteFile(filepath.Join(art, "App-1.2.3-windows-amd64.msi"), payload, 0o644); err != nil {
		t.Fatal(err)
	}
	captureStdout(t, func() {
		if err := appcast(context.Background(), AppcastOptions{Dir: root, BaseURLs: []string{"https://cdn"}}, &AppcastResult{}); err != nil {
			t.Fatal(err)
		}
	})
	raw, _ := os.ReadFile(filepath.Join(art, "appcast.json"))
	var ac staticAppcast
	if err := json.Unmarshal(raw, &ac); err != nil {
		t.Fatal(err)
	}
	if ac.MinimumVersion != "1.1.0" || !ac.Critical || ac.PhasedRolloutHours != 72 {
		t.Fatalf("manifest = %+v", ac)
	}
	e := ac.Platforms["windows-amd64"]
	if len(e.Signatures) != 1 {
		t.Fatalf("signatures = %v", e.Signatures)
	}
	for _, c := range []struct {
		key ed25519.PrivateKey
		sig string
	}{{main, e.SignatureBase64}, {next, e.Signatures[0]}} {
		b, _ := base64.StdEncoding.DecodeString(c.sig)
		if !ed25519.Verify(c.key.Public().(ed25519.PublicKey), payload, b) {
			t.Error("a signature does not verify with its key")
		}
	}
}

func TestAnEmptyRotationKeyStopsTheRelease(t *testing.T) {
	_, main, _ := ed25519.GenerateKey(nil)
	t.Setenv("SCORIX_TEST_MAIN", base64.StdEncoding.EncodeToString(main))
	t.Setenv("SCORIX_TEST_NEXT", "")
	root := t.TempDir()
	yaml := "name: example.com/app\napp:\n  name: App\n  version: 1.2.3\npackage:\n  update:\n    appcast: true\n    sign_key_env: SCORIX_TEST_MAIN\n    sign_key_envs: [SCORIX_TEST_NEXT]\n"
	_ = os.WriteFile(filepath.Join(root, "scorix.yaml"), []byte(yaml), 0o644)
	_ = os.MkdirAll(filepath.Join(root, "artifacts"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "artifacts", "App-1.2.3-windows-amd64.msi"), []byte("x"), 0o644)
	var err error
	captureStdout(t, func() {
		err = appcast(context.Background(), AppcastOptions{Dir: root}, &AppcastResult{})
	})
	if err == nil || !strings.Contains(err.Error(), "SCORIX_TEST_NEXT") {
		t.Fatalf("err = %v", err)
	}
}
