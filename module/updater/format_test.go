package updater

import (
	"context"
	"errors"
	"testing"
)

func multiFormat(version string) StaticAppcast {
	entry := func(file, format string) PlatformArtifact {
		return PlatformArtifact{URLs: []string{"https://cdn/" + file}, SignatureBase64: "sig", Format: format}
	}
	return StaticAppcast{Version: version, Notes: "n", Platforms: map[string]PlatformArtifact{
		"linux-amd64":          entry("App-"+version+"-linux-amd64.AppImage", "appimage"),
		"linux-amd64.appimage": entry("App-"+version+"-linux-amd64.AppImage", "appimage"),
		"linux-amd64.deb":      entry("app_"+version+"_amd64.deb", "deb"),
	}}
}

func debCopy(withApt bool) installEnv {
	return installEnv{goos: "linux", exe: "/usr/bin/app", exists: func(p string) bool {
		return p == "/var/lib/dpkg/info/app.list" || (withApt && p == "/etc/apt/sources.list.d/app.list")
	}}
}

func check(t *testing.T, manifest StaticAppcast, env installEnv, cfg Config) (*Result, error) {
	t.Helper()
	srv := serveManifest(t, manifest)
	cfg.CurrentVersion, cfg.PlatformKey = "1.0.0", "linux-amd64"
	m := &UpdaterModule{cfg: cfg, dataDir: t.TempDir(), provider: NewAppcastProvider(srv.URL)}
	asInstalled(t, env)
	return m.CheckForUpdate(context.Background())
}

func TestADebCopyIsOfferedTheDebNotTheAppImage(t *testing.T) {
	res, err := check(t, multiFormat("1.1.0"), debCopy(false), Config{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Format != "deb" || len(res.ArtifactURLs) != 1 || res.ArtifactURLs[0] != "https://cdn/app_1.1.0_amd64.deb" || res.Install != InstallManual {
		t.Fatalf("res = %+v", res)
	}
}

func TestADebCopyFromAnAptRepoGetsTheAptCommand(t *testing.T) {
	res, err := check(t, multiFormat("1.1.0"), debCopy(true), Config{})
	if err != nil || res.Install != InstallApt || res.UpdateCommand == "" || res.Format != "deb" {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
}

func TestAnAppImageCopyStillGetsTheAppImage(t *testing.T) {
	env := installEnv{goos: "linux", exe: "/tmp/.mount_App/usr/bin/App", appImage: "/home/me/App.AppImage", appDir: "/tmp/.mount_App", exists: func(string) bool { return false }}
	res, err := check(t, multiFormat("1.1.0"), env, Config{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Format != "appimage" || res.ArtifactURLs[0] != "https://cdn/App-1.1.0-linux-amd64.AppImage" {
		t.Fatalf("res = %+v", res)
	}
}

func TestAManifestFromBeforeFormatsStillServesEveryCopy(t *testing.T) {
	old := StaticAppcast{Version: "1.1.0", Platforms: map[string]PlatformArtifact{
		"linux-amd64": {URLs: []string{"https://cdn/App-1.1.0-linux-amd64.AppImage"}},
	}}
	res, err := check(t, old, debCopy(false), Config{})
	if err != nil || !res.HasUpdate || res.Install != InstallManual {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
}

func TestTheFormatSettingOverridesDetection(t *testing.T) {
	res, err := check(t, multiFormat("1.1.0"), installEnv{goos: "linux", exe: "/opt/app/app", exists: func(string) bool { return false }}, Config{Format: "deb"})
	if err != nil || res.Format != "deb" {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
}

func TestFullUpdateNeverDownloadsAFormatItCannotInstall(t *testing.T) {
	srv := serveManifest(t, multiFormat("1.1.0"))
	env := installEnv{goos: "linux", exe: "/tmp/.mount_App/usr/bin/App", appImage: "/home/me/App.AppImage", appDir: "/tmp/.mount_App", exists: func(string) bool { return false }}
	m := &UpdaterModule{cfg: Config{CurrentVersion: "1.0.0", PlatformKey: "linux-amd64", Format: "deb"}, dataDir: t.TempDir(), provider: NewAppcastProvider(srv.URL)}
	asInstalled(t, env)
	if _, err := m.FullUpdate(context.Background()); !errors.Is(err, ErrCannotSelfUpdate) {
		t.Fatalf("err = %v, want ErrCannotSelfUpdate", err)
	}
}

func TestInstallFormat(t *testing.T) {
	none := func(string) bool { return false }
	for name, c := range map[string]struct {
		env  installEnv
		want string
	}{
		"windows":          {installEnv{goos: "windows", exe: `C:\App\App.exe`, exists: none}, ""},
		"deb":              {debCopy(false), "deb"},
		"usr bin, no dpkg": {installEnv{goos: "linux", exe: "/usr/bin/app", exists: none}, ""},
		"elsewhere":        {installEnv{goos: "linux", exe: "/opt/app/app", exists: func(string) bool { return true }}, ""},
	} {
		if got := installFormat(c.env); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}
