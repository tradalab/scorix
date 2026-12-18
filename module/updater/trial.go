package updater

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/tradalab/scorix/logger"
)

const (
	trialFile      = "updater_trial"
	failedFile     = "updater_failed"
	maxTrialStarts = 3
	trialQuitAfter = 3 * time.Second

	rolledBackSuffix = ".back"
)

var (
	trialConfirmAfter = 10 * time.Second
	relaunchRestored  = relaunchAndExit
)

type trial struct {
	From   string `json:"from"`
	To     string `json:"to"`
	Floor  string `json:"floor"`
	Target string `json:"target"`
	Starts int    `json:"starts"`
}

type trialRun struct {
	pending *trial
	started time.Time
	timer   *time.Timer
}

// Rollback names the version this copy went back from; Version is empty when none failed.
type Rollback struct {
	Version string `json:"version"`
}

// JS: scorix.invoke("mod:updater:FailedVersion", null) - the update that did not start and was
// rolled back. CheckForUpdate stays quiet about it; CheckNow still offers it.
func (m *UpdaterModule) FailedVersion(context.Context) (*Rollback, error) {
	return &Rollback{Version: m.readState(failedFile)}, nil
}

// LoadFirst puts the updater ahead of the other modules, so a release whose modules fail to load
// is still counted and rolled back.
func (m *UpdaterModule) LoadFirst() {}

func backupOf(target string) string { return target + ".old" }

func trialTarget(env installEnv, path string) string {
	switch env.goos {
	case "linux":
		return env.runningAppImage()
	case "darwin":
		if i := strings.Index(env.exe, ".app/Contents/MacOS/"); i >= 0 {
			return env.exe[:i+len(".app")]
		}
	case "windows":
		if isNSIS(path) && installFormat(env) == "nsis" {
			return env.exe
		}
	}
	return ""
}

func (m *UpdaterModule) beginTrial(res *Result, floor string) string {
	target := trialTarget(installEnvNow(), res.LocalPath)
	if target == "" {
		return ""
	}
	t := trial{From: m.cfg.CurrentVersion, To: res.NewVersion, Floor: floor, Target: target}
	_ = m.removeState(trialFile + rolledBackSuffix)
	if err := m.saveTrial(t); err != nil {
		logger.Warn(fmt.Sprintf("[updater] no rollback for this update: %v", err))
		return ""
	}
	return m.statePath(trialFile)
}

func (m *UpdaterModule) saveTrial(t trial) error {
	b, err := json.Marshal(t)
	if err != nil {
		return err
	}
	return m.writeState(trialFile, string(b))
}

func (m *UpdaterModule) endTrial() {
	_ = m.removeState(trialFile)
	_ = m.removeState(trialFile + ".pid")
	_ = m.removeState(trialFile + rolledBackSuffix)
}

func (m *UpdaterModule) loadTrial() {
	if failed := m.readState(failedFile); failed != "" && !isNewer(failed, m.cfg.CurrentVersion) {
		_ = m.removeState(failedFile)
	}
	raw := m.readState(trialFile)
	if raw == "" {
		return
	}
	var t trial
	if err := json.Unmarshal([]byte(raw), &t); err != nil || t.Target == "" {
		m.endTrial()
		return
	}
	switch ensureV(m.cfg.CurrentVersion) {
	case ensureV(t.To):
		t.Starts++
		if t.Starts > maxTrialStarts && m.rollBack(t) {
			return
		}
		if err := m.saveTrial(t); err != nil {
			logger.Warn(fmt.Sprintf("[updater] cannot count the starts of %s: %v", t.To, err))
		}
		_ = m.writeState(trialFile+".pid", strconv.Itoa(os.Getpid()))
		m.trial.pending = &t
	case ensureV(t.From):
		if _, err := os.Stat(m.statePath(trialFile) + rolledBackSuffix); err != nil {
			return
		}
		logger.Warn(fmt.Sprintf("[updater] %s did not stay installed; running %s again", t.To, t.From))
		m.restoreFloor(t.Floor)
		_ = m.writeState(failedFile, t.To)
		_ = os.RemoveAll(t.Target + ".bad")
		_ = os.RemoveAll(backupOf(t.Target))
		m.endTrial()
	default:
		m.endTrial()
	}
}

func (m *UpdaterModule) rollBack(t trial) bool {
	if err := restoreBackup(t.Target); err != nil {
		logger.Warn(fmt.Sprintf("[updater] %s keeps failing to start and %s could not be restored: %v", t.To, t.From, err))
		return false
	}
	_ = m.writeState(trialFile+rolledBackSuffix, t.To)
	logger.Warn(fmt.Sprintf("[updater] %s failed to start %d times; going back to %s", t.To, maxTrialStarts, t.From))
	relaunchRestored(t.Target)
	return true
}

func restoreBackup(target string) error {
	backup, bad := backupOf(target), target+".bad"
	if _, err := os.Stat(backup); err != nil {
		return err
	}
	_ = os.RemoveAll(bad)
	if err := os.Rename(target, bad); err != nil {
		return err
	}
	if err := os.Rename(backup, target); err != nil {
		return errors.Join(err, os.Rename(bad, target))
	}
	_ = os.RemoveAll(bad)
	return nil
}

func (m *UpdaterModule) OnStart() error {
	m.flow.mu.Lock()
	defer m.flow.mu.Unlock()
	if m.trial.pending == nil {
		return nil
	}
	m.trial.started = now()
	m.trial.timer = time.AfterFunc(trialConfirmAfter, m.confirmTrial)
	return nil
}

func (m *UpdaterModule) confirmTrial() {
	m.flow.mu.Lock()
	defer m.flow.mu.Unlock()
	t := m.trial.pending
	m.trial.pending = nil
	if m.trial.timer != nil {
		m.trial.timer.Stop()
	}
	if t == nil {
		return
	}
	m.endTrial()
	_ = os.RemoveAll(backupOf(t.Target))
	logger.Info(fmt.Sprintf("[updater] %s started well; the previous version was removed", t.To))
}

func (m *UpdaterModule) settleTrial() {
	m.flow.mu.Lock()
	ran := m.trial.pending != nil && !m.trial.started.IsZero() && now().Sub(m.trial.started) >= trialQuitAfter
	if !ran {
		m.trial.pending = nil
		if m.trial.timer != nil {
			m.trial.timer.Stop()
		}
	}
	m.flow.mu.Unlock()
	if ran {
		m.confirmTrial()
	}
}

const trialWatch = `while kill -0 "$1" 2>/dev/null; do sleep 0.2; done
marker="$2"; target="$3"; shift 3
"$@" &
app=$!; n=0
while [ $n -lt 150 ]; do
  [ -e "$marker" ] || exit 0
  if ! kill -0 $app 2>/dev/null; then
    wait $app && exit 0
    if [ -r "$marker.pid" ] && kill -0 "$(cat "$marker.pid")" 2>/dev/null; then exit 0; fi
    [ -e "$target.old" ] || exit 1
    rm -rf "$target.bad"
    mv "$target" "$target.bad" && mv "$target.old" "$target" || exit 1
    : > "$marker.back"
    rm -rf "$target.bad"
    exec "$@"
  fi
  sleep 0.2; n=$((n+1))
done`

func startTrial(pid int, marker, target string, args ...string) (*exec.Cmd, error) {
	cmd := exec.Command("sh", append([]string{"-c", trialWatch, "sh", strconv.Itoa(pid), marker, target}, args...)...)
	closeInheritedOnExec()
	return cmd, cmd.Start()
}

func relaunchAndExit(target string) {
	switch runtime.GOOS {
	case "windows":
		_ = startAfterExitWindows(os.Getpid(), target)
	case "darwin":
		relaunchAfterExit("open", target)
	default:
		relaunchAfterExit(target)
	}
	os.Exit(1)
}

func startAfterExitWindows(pid int, exe string) error {
	if strings.ContainsAny(exe, "'\"`\r\n") {
		return fmt.Errorf("refusing to relaunch: unsafe characters in %q", exe)
	}
	cmd := exec.Command("powershell.exe", "-NoProfile", "-ExecutionPolicy", "Bypass", "-Command", waitThenStart(pid, exe))
	cmd.Dir = filepath.Dir(exe)
	return cmd.Start()
}

func waitThenStart(pid int, exe string) string {
	return fmt.Sprintf(`Wait-Process -Id %d -ErrorAction SilentlyContinue; Start-Process -FilePath '%s'`, pid, exe)
}

func macRelaunch(appPath, exe string) []string {
	return []string{filepath.Join(appPath, "Contents", "MacOS", filepath.Base(exe))}
}
