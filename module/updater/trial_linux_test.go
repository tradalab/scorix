package updater

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

type installedImage struct {
	m      *UpdaterModule
	target string
}

func (i installedImage) holds(t *testing.T, want string) {
	t.Helper()
	got, err := os.ReadFile(i.target)
	if err != nil || string(got) != want {
		t.Fatalf("the installed image holds %q (%v), want %q", got, err, want)
	}
	if _, err := os.Stat(i.target + ".bad"); !os.IsNotExist(err) {
		t.Fatalf("the failed image was left behind: %v", err)
	}
}

func onTrial(t *testing.T, running string, starts int) installedImage {
	t.Helper()
	dir := t.TempDir()
	i := installedImage{target: filepath.Join(dir, "App.AppImage")}
	for path, body := range map[string]string{i.target: "new", i.target + ".old": "old"} {
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	i.m = &UpdaterModule{cfg: Config{CurrentVersion: running}, dataDir: dir}
	i.m.writeFloor("v2.0.0")
	if err := i.m.saveTrial(trial{From: "v1.0.0", To: "v2.0.0", Floor: "v1.0.0", Target: i.target, Starts: starts}); err != nil {
		t.Fatal(err)
	}
	return i
}

func relaunches(t *testing.T) *[]string {
	t.Helper()
	old := relaunchRestored
	t.Cleanup(func() { relaunchRestored = old })
	var got []string
	relaunchRestored = func(target string) { got = append(got, target) }
	return &got
}

func TestAnUpdateThatKeepsFailingToStartGoesBack(t *testing.T) {
	again := relaunches(t)
	i := onTrial(t, "v2.0.0", 0)
	for n := 1; n <= maxTrialStarts; n++ {
		i.m.loadTrial()
		if len(*again) != 0 {
			t.Fatalf("start %d already went back", n)
		}
	}
	i.holds(t, "new")
	i.m.loadTrial()
	i.holds(t, "old")
	if _, err := os.Stat(i.m.statePath(trialFile) + rolledBackSuffix); err != nil {
		t.Fatalf("the previous version cannot tell a rollback from a second copy: %v", err)
	}
	if len(*again) != 1 || (*again)[0] != i.target {
		t.Fatalf("relaunched %v, want the restored image once", *again)
	}
}

func TestARolledBackVersionIsRememberedAndTheFloorReturns(t *testing.T) {
	i := onTrial(t, "v1.0.0", 1)
	if err := restoreBackup(i.target); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(i.m.statePath(trialFile)+rolledBackSuffix, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	i.m.loadTrial()
	if got := i.m.readFloor(); got != "v1.0.0" {
		t.Fatalf("floor = %q, so no fixed 2.0.0 could be installed again", got)
	}
	got, err := i.m.FailedVersion(t.Context())
	if err != nil || got.Version != "v2.0.0" {
		t.Fatalf("FailedVersion = %+v, %v", got, err)
	}
	if i.m.readState(trialFile) != "" {
		t.Fatal("the trial outlives the rollback")
	}

	i.m.provider = &fixedProvider{res: &Result{HasUpdate: true, NewVersion: "v2.0.0", Critical: true}}
	if res, err := i.m.check(t.Context(), false); err == nil || res.HasUpdate {
		t.Fatalf("a background check offered the version that failed: %+v, %v", res, err)
	}
	if res, err := i.m.check(t.Context(), true); err != nil || !res.HasUpdate {
		t.Fatalf("the user asked and was refused: %+v, %v", res, err)
	}
	i.m.provider = &fixedProvider{res: &Result{HasUpdate: true, NewVersion: "v2.0.1"}}
	if res, err := i.m.check(t.Context(), false); err != nil || !res.HasUpdate {
		t.Fatalf("the fixed version is held back too: %+v, %v", res, err)
	}

	i.m.cfg.CurrentVersion = "v2.0.1"
	i.m.loadTrial()
	if i.m.readState(failedFile) != "" {
		t.Fatal("a copy past the failed version still reports it")
	}
}

func TestAnUpdateThatStaysUpIsConfirmed(t *testing.T) {
	old := trialConfirmAfter
	trialConfirmAfter = 20 * time.Millisecond
	t.Cleanup(func() { trialConfirmAfter = old })
	i := onTrial(t, "v2.0.0", 0)
	i.m.loadTrial()
	if err := i.m.OnStart(); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if _, err := os.Stat(i.target + ".old"); os.IsNotExist(err) {
			break
		}
		if time.Now().After(end) {
			t.Fatal("the update was never confirmed")
		}
	}
	if i.m.readState(trialFile) != "" {
		t.Fatal("confirmed, yet the trial is still there")
	}
	i.holds(t, "new")
}

func TestQuittingConfirmsOnlyACopyThatRan(t *testing.T) {
	for _, c := range []struct {
		name      string
		start     bool
		ran       time.Duration
		confirmed bool
	}{
		{"modules failed to start", false, 0, false},
		{"gone at once", true, time.Second, false},
		{"used and closed", true, 4 * time.Second, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			i := onTrial(t, "v2.0.0", 0)
			at := time.Now()
			now = func() time.Time { return at }
			t.Cleanup(func() { now = time.Now })
			i.m.loadTrial()
			if c.start {
				_ = i.m.OnStart()
			}
			at = at.Add(c.ran)
			if err := i.m.OnStop(); err != nil {
				t.Fatal(err)
			}
			if got := i.m.readState(trialFile) == ""; got != c.confirmed {
				t.Fatalf("confirmed = %v, want %v", got, c.confirmed)
			}
		})
	}
}

func TestAMissingBackupKeepsTheNewVersionRunning(t *testing.T) {
	again := relaunches(t)
	i := onTrial(t, "v2.0.0", maxTrialStarts)
	if err := os.Remove(i.target + ".old"); err != nil {
		t.Fatal(err)
	}
	i.m.loadTrial()
	i.holds(t, "new")
	if len(*again) != 0 {
		t.Fatal("relaunched with nothing restored, which loops")
	}
}

func TestInstallingOverAnAppImageStartsATrial(t *testing.T) {
	s := offered(t, serveAll, func(r *Result) { r.NewVersion = "v2.0.0" })
	asInstalled(t, installEnv{goos: "linux", exe: "/tmp/.mount_App/usr/bin/app", appImage: "/home/u/App.AppImage", appDir: "/tmp/.mount_App", exists: func(string) bool { return false }})
	marker := s.m.beginTrial(&Result{NewVersion: "v2.0.0", LocalPath: "/x/installer.AppImage"}, "v1.0.0")
	if marker == "" {
		t.Fatal("no trial, so a broken release cannot be undone")
	}
	var got trial
	if err := json.Unmarshal([]byte(s.m.readState(trialFile)), &got); err != nil {
		t.Fatal(err)
	}
	if want := (trial{From: "v1.0.0", To: "v2.0.0", Floor: "v1.0.0", Target: "/home/u/App.AppImage"}); got != want {
		t.Fatalf("trial = %+v, want %+v", got, want)
	}
}

func TestOnlyWhatCanBeRestoredGoesOnTrial(t *testing.T) {
	nsis := installEnv{goos: "windows", exe: `C:\Users\u\App\app.exe`, exists: func(p string) bool { return p == `C:\Users\u\App\uninstall.exe` }}
	msi := installEnv{goos: "windows", exe: `C:\Program Files\App\app.exe`, exists: func(string) bool { return false }}
	mac := installEnv{goos: "darwin", exe: "/Applications/App.app/Contents/MacOS/app"}
	for _, c := range []struct {
		env        installEnv
		path, want string
	}{
		{nsis, `C:\t\installer.exe`, nsis.exe},
		{nsis, `C:\t\installer.msi`, ""},
		{msi, `C:\t\installer.msi`, ""},
		{msi, `C:\t\installer.exe`, ""},
		{mac, "/t/installer.dmg", "/Applications/App.app"},
	} {
		if got := trialTarget(c.env, c.path); got != c.want {
			t.Errorf("trialTarget(%s, %s) = %q, want %q", c.env.exe, c.path, got, c.want)
		}
	}
}

func TestTheRelaunchWatchesTheNewVersion(t *testing.T) {
	gone := exec.Command("true")
	if err := gone.Run(); err != nil {
		t.Fatal(err)
	}
	for _, shell := range []string{"dash", "bash"} {
		bin, err := exec.LookPath(shell)
		if err != nil {
			t.Logf("%s is not here; not checked", shell)
			continue
		}
		for _, c := range []struct {
			name, app, want string
			marker          bool
		}{
			{"crashes", "#!/bin/sh\nexit 7\n", "old", true},
			{"cannot be executed", "\x7fELF garbage", "old", true},
			{"quits cleanly", "#!/bin/sh\nexit 0\n", "new", true},
			{"confirmed, then crashes", "#!/bin/sh\nrm \"$MARK\"; exit 7\n", "new", true},
			{"hands over to a child", "#!/bin/sh\nsleep 3 &\necho $! > \"$MARK.pid\"; exit 1\n", "new", true},
		} {
			t.Run(shell+"/"+c.name, func(t *testing.T) {
				dir := t.TempDir()
				target, marker, ran := filepath.Join(dir, "My App.AppImage"), filepath.Join(dir, "mark"), filepath.Join(dir, "ran")
				old := fmt.Sprintf("#!/bin/sh\ntouch %q\n", ran)
				for path, body := range map[string]string{target: c.app, target + ".old": old, marker: "{}"} {
					if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
						t.Fatal(err)
					}
				}
				cmd := exec.Command(bin, "-c", trialWatch, "sh", strconv.Itoa(gone.Process.Pid), marker, target, target)
				cmd.Env = append(os.Environ(), "MARK="+marker)
				_ = cmd.Run()
				got, _ := os.ReadFile(target)
				if back := string(got) == old; back != (c.want == "old") {
					t.Fatalf("after the app %s the target holds %q", c.name, got)
				}
				if _, err := os.Stat(ran); (err == nil) != (c.want == "old") {
					t.Fatalf("the previous version started: %v", err == nil)
				}
				if _, err := os.Stat(marker + rolledBackSuffix); (err == nil) != (c.want == "old") {
					t.Fatalf("rollback recorded: %v", err == nil)
				}
			})
		}
	}
}

func TestSwappingForATrialKeepsThePreviousImage(t *testing.T) {
	dir := t.TempDir()
	target, next := filepath.Join(dir, "App.AppImage"), filepath.Join(dir, "next")
	_ = os.WriteFile(target, []byte("old"), 0o755)
	_ = os.WriteFile(next, []byte("new"), 0o600)
	if err := swapAppImage(next, target, true); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(target + ".old"); string(got) != "old" {
		t.Fatalf("backup holds %q", got)
	}
	if err := restoreBackup(target); err != nil {
		t.Fatal(err)
	}
	(installedImage{target: target}).holds(t, "old")
}

func TestAnotherCopyOfThePreviousVersionDoesNotUndoTheUpdate(t *testing.T) {
	i := onTrial(t, "v1.0.0", 0)
	i.m.loadTrial()
	if i.m.readState(failedFile) != "" || i.m.readFloor() != "v2.0.0" {
		t.Fatalf("2.0.0 never failed, yet failed=%q floor=%q", i.m.readState(failedFile), i.m.readFloor())
	}
	if _, err := os.Stat(i.target + ".old"); err != nil {
		t.Fatalf("the backup of a running trial was deleted: %v", err)
	}
	if i.m.readState(trialFile) == "" {
		t.Fatal("the trial of 2.0.0 was dropped before 2.0.0 ever started")
	}
}

func TestAFailedInstallDropsTheTrial(t *testing.T) {
	s := offered(t, serveAll, nil)
	asInstalled(t, installEnv{goos: "linux", exe: "/tmp/.mount_App/usr/bin/app", appImage: "/home/u/App.AppImage", appDir: "/tmp/.mount_App", exists: func(string) bool { return false }})
	if _, err := s.m.DownloadUpdate(t.Context()); err != nil {
		t.Fatal(err)
	}
	var marker string
	old := runInstaller
	runInstaller = func(_ context.Context, _ string, _ bool, m string) error { marker = m; return errors.New("disk full") }
	t.Cleanup(func() { runInstaller = old })
	if _, err := s.m.InstallUpdate(t.Context()); err == nil {
		t.Fatal("failure reported as success")
	}
	if marker == "" || s.m.readState(trialFile) != "" {
		t.Fatalf("marker %q handed, trial left %q", marker, s.m.readState(trialFile))
	}
}

func TestAMacRelaunchRunsTheAppItself(t *testing.T) {
	got := macRelaunch("/Applications/My App.app", "/Applications/My App.app/Contents/MacOS/myapp")
	if want := "/Applications/My App.app/Contents/MacOS/myapp"; len(got) != 1 || got[0] != want {
		t.Fatalf("relaunch %v; open -W answers 0 after a crash, so the watchdog never sees it", got)
	}
}
