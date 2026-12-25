// Package updater is an Ed25519-verified remote auto-updater module.
package updater

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"github.com/tradalab/scorix/logger"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/tradalab/scorix/fetch"
	"github.com/tradalab/scorix/module"
	"golang.org/x/mod/semver"
)

// SEALED (no `env` tags): the update source, signing key and platform key decide
// what code we download and trust - env/runtime-file override would be an RCE
// vector, so changing them needs a rebuild with a new embedded manifest.
type Config struct {
	Provider        string   `json:"provider"`    // "appcast" or "github"
	GitHubRepo      string   `json:"github_repo"` // user/repo for github provider
	Endpoints       []string `json:"endpoints"`   // appcast manifest URLs, tried in order; none is primary, the first that answers wins
	PublicKeyBase64 string   `json:"public_key_base_64"`
	PlatformKey     string   `json:"platform_key"` // Leave empty for auto `{os}-{arch}`
	Format          string   `json:"format"`       // msi | nsis | dmg | appimage | deb; empty detects how this copy was installed
	// Accepted besides public_key_base_64, so a release signed with a new key installs on copies
	// that shipped before the rotation.
	PublicKeysBase64 []string            `json:"public_keys_base_64"`
	Channels         map[string][]string `json:"channels"` // name -> endpoints; endpoints is the default channel
	AuthHosts        []string            `json:"auth_hosts"`
	ForceElevate     bool                `json:"force_elevate"`
	CurrentVersion   string              `json:"current_version"`
}

type UpdateProvider interface {
	CheckForUpdate(ctx context.Context, currentVersion, platformKey string) (*Result, error)
}

type Result struct {
	HasUpdate    bool     `json:"has_update"`
	NewVersion   string   `json:"new_version"`
	Notes        string   `json:"notes"`
	ArtifactURLs []string `json:"artifact_urls"`
	SigBase64    string   `json:"sig_base64"`
	Elevate      bool     `json:"elevate"`
	LocalPath    string   `json:"local_path"`
	// Install says how this copy updates: self (FullUpdate installs it), apt (the package manager does,
	// with UpdateCommand) or manual (the user downloads the new version).
	Install       string   `json:"install"`
	UpdateCommand string   `json:"update_command"`
	Format        string   `json:"format"`
	Critical      bool     `json:"critical"`
	PubDate       string   `json:"pub_date"`
	Channel       string   `json:"channel"`
	Signatures    []string `json:"-"`
	phasedHours   int
}

var (
	ErrNoUpdate           = errors.New("no update available")
	ErrSignatureMissing   = errors.New("signature missing in appcast")
	ErrSignatureInvalid   = errors.New("signature invalid")
	ErrUnknownAppcastType = errors.New("unknown appcast shape")
	// ErrPlatformNotInAppcast: the manifest offers a newer version with no installer for this platform. A copy
	// installed by apt still reports the update, since apt installs it.
	ErrPlatformNotInAppcast = errors.New("platform not found in appcast")
	ErrInstalledByApt       = errors.New("installed by apt, update it with")
	ErrCannotSelfUpdate     = errors.New("this copy cannot install an update itself (only an msi, a .app bundle or an AppImage can): download the new version")
)

type UpdaterModule struct {
	cfg      Config
	provider UpdateProvider
	dataDir  string // holds the anti-rollback floor file; empty -> fallback under os.UserConfigDir()
	ipc      *module.ModuleIPC
	flow     flowState
	auth     Auth
	trial    trialRun
}

func New() *UpdaterModule {
	return &UpdaterModule{}
}

func (m *UpdaterModule) Name() string    { return "updater" }
func (m *UpdaterModule) Version() string { return "1.0.0" }

func (m *UpdaterModule) OnLoad(ctx *module.Context) error {
	logger.Info(fmt.Sprintf("[updater] loading (v%s)", m.Version()))

	if err := ctx.Decode(&m.cfg); err != nil {
		return fmt.Errorf("decode config: %w", err)
	}
	// Config is sealed: this logs and drops any env/runtime-file override attempt.
	if err := ctx.ApplyOverrides(&m.cfg); err != nil {
		return fmt.Errorf("apply overrides: %w", err)
	}

	m.dataDir = ctx.DataDir

	// SECURITY: AppVersion/dataDir derive from env-overridable app.version/app.name,
	// so env control can lower the floor base or move the floor file. Foothold-gated
	// and defended in depth (on-disk floor wins via max() in rollbackFloor; every
	// update must be strictly newer AND pass Ed25519). TODO: anchor CurrentVersion to
	// a build-stamped constant and the floor file to the SEALED app.identifier.
	if m.cfg.CurrentVersion == "" {
		m.cfg.CurrentVersion = ctx.AppVersion
	}

	if m.cfg.PlatformKey == "" {
		m.cfg.PlatformKey = fmt.Sprintf("%s-%s", runtime.GOOS, runtime.GOARCH) // e.g. windows-amd64
	}

	if err := m.checkEndpoints(); err != nil {
		return err
	}
	if m.cfg.Provider == "github" {
		gh := NewGitHubProvider(m.cfg.GitHubRepo)
		m.provider = gh
		gh.client = m.feedClient()
		logger.Info(fmt.Sprintf("[updater] using GitHub provider: repo=%s, platform=%s", m.cfg.GitHubRepo, m.cfg.PlatformKey))
	} else {
		m.provider = appcastChain(m.cfg.Endpoints, m.feedClient())
		logger.Info(fmt.Sprintf("[updater] using Appcast provider: %d endpoint(s), platform=%s", len(m.cfg.Endpoints), m.cfg.PlatformKey))
	}

	if ctx.App != nil {
		m.loadTrial()
	}

	m.ipc = ctx.IPC
	module.Expose(m, "CheckForUpdate", ctx.IPC, module.AtDevice())
	module.Expose(m, "CheckNow", ctx.IPC, module.AtDevice())
	module.Expose(m, "FullUpdate", ctx.IPC, module.AtDevice())
	module.Expose(m, "DownloadUpdate", ctx.IPC, module.AtDevice())
	module.Expose(m, "InstallUpdate", ctx.IPC, module.AtDevice())
	module.Expose(m, "InstallOnQuit", ctx.IPC, module.AtDevice())
	module.Expose(m, "Cancel", ctx.IPC, module.AtDevice())
	module.Expose(m, "SkipVersion", ctx.IPC, module.AtDevice())
	module.Expose(m, "SetChannel", ctx.IPC, module.AtDevice())
	module.Expose(m, "Channel", ctx.IPC, module.AtDevice())
	module.Expose(m, "FailedVersion", ctx.IPC, module.AtDevice())

	return nil
}

func defaultClient() *http.Client {
	return &http.Client{
		Timeout:       30 * time.Second,
		CheckRedirect: secureRedirect,
	}
}

func (m *UpdaterModule) feedClient() *http.Client {
	if m.auth == nil {
		return nil
	}
	return m.authorized(defaultClient())
}

// No overall timeout: one covers reading the body, so an installer that takes longer than it
// to arrive could never be downloaded. A stalled transfer is caught by the caller instead.
func downloadClient() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.ResponseHeaderTimeout = 30 * time.Second
	return &http.Client{Transport: t, CheckRedirect: secureRedirect}
}

// Every redirect hop must stay secure: cross-host https is fine (CDN), but a
// downgrade to plain http on a remote host (MITM) is refused.
func secureRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return fmt.Errorf("stopped after 10 redirects")
	}
	return checkSecureURL(req.URL.String())
}

// Rejects non-https update URLs (loopback http allowed for local testing) to block MITM/downgrade.
func checkSecureURL(rawurl string) error {
	u, err := url.Parse(rawurl)
	if err != nil {
		return fmt.Errorf("invalid update URL: %w", err)
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		switch u.Hostname() {
		case "localhost", "127.0.0.1", "::1":
			return nil
		}
		return fmt.Errorf("insecure update URL (plain http to non-loopback host %q): refusing", u.Host)
	default:
		return fmt.Errorf("unsupported update URL scheme %q (want https)", u.Scheme)
	}
}

func httpGet(ctx context.Context, c *http.Client, url string, headers map[string]string) ([]byte, error) {
	if err := checkSecureURL(url); err != nil {
		return nil, err
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	req.Header.Set("User-Agent", "Scorix-Module-Updater/1.0")
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNoContent {
		return nil, ErrNoUpdate
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, httpStatusError(resp.StatusCode)
	}
	return io.ReadAll(resp.Body)
}

type httpStatusError int

func (e httpStatusError) Error() string { return fmt.Sprintf("bad status %d", int(e)) }

func isNewer(remote, local string) bool {
	r := ensureV(remote)
	l := ensureV(local)
	return semver.IsValid(r) && semver.IsValid(l) && semver.Compare(r, l) > 0
}

func ensureV(v string) string {
	if len(v) > 0 && v[0] != 'v' {
		return "v" + v
	}
	return v
}

// Anti-rollback floor: highest version ever accepted; reject anything not strictly
// newer than max(CurrentVersion, floor), defeating signed-but-old replays.

func (m *UpdaterModule) floorPath() string {
	dir := m.dataDir
	if dir == "" {
		if cfg, err := os.UserConfigDir(); err == nil {
			dir = filepath.Join(cfg, "scorix")
		}
	}
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "updater_floor")
}

func (m *UpdaterModule) readFloor() string {
	p := m.floorPath()
	if p == "" {
		return ""
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// Best-effort: a write failure is logged, never fatal - must not abort an update.
func (m *UpdaterModule) writeFloor(version string) {
	p := m.floorPath()
	if p == "" {
		logger.Info("[updater] anti-rollback: no data dir available - skipping floor persist")
		return
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		logger.Info(fmt.Sprintf("[updater] anti-rollback: mkdir floor dir failed (best-effort): %v", err))
		return
	}
	if err := os.WriteFile(p, []byte(version+"\n"), 0o600); err != nil {
		logger.Info(fmt.Sprintf("[updater] anti-rollback: write floor failed (best-effort): %v", err))
		return
	}
}

func (m *UpdaterModule) restoreFloor(prev string) {
	if prev != "" {
		m.writeFloor(prev)
		return
	}
	if p := m.floorPath(); p != "" {
		_ = os.Remove(p)
	}
}

// max(CurrentVersion, persistedFloor) - the version an update must EXCEED to be accepted.
func (m *UpdaterModule) rollbackFloor() string {
	floor := m.cfg.CurrentVersion
	if persisted := m.readFloor(); isNewer(persisted, floor) {
		floor = persisted
	}
	return floor
}

var progressLog = func(msg string) { logger.Info(msg) }

func (m *UpdaterModule) Download(ctx context.Context, c *http.Client, rawurl string) (string, error) {
	if err := checkSecureURL(rawurl); err != nil {
		return "", err
	}
	u, err := url.Parse(rawurl)
	if err != nil {
		return "", fmt.Errorf("parse url: %w", err)
	}
	// Private 0700 dir so no other local process can swap the artifact between verify
	// and install (TOCTOU); extension constrained to a known installer type so a
	// hostile URL can't pick a suffix that flows into the installer.
	dir, err := os.MkdirTemp("", "scorix-update-")
	if err != nil {
		return "", fmt.Errorf("create update dir: %w", err)
	}
	dst := filepath.Join(dir, "installer"+safeInstallerExt(filepath.Ext(filepath.Base(u.Path))))

	var loggedAt int64
	var loggedPct float64
	progress := func(p fetch.Progress) {
		// Every 32 KiB chunk was a line: 3,200 of them for a 100 MB installer, into a
		// rotating log file. Steps instead, so the line count does not follow the size.
		if p.Total > 0 {
			percent := float64(p.Done) / float64(p.Total) * 100
			if percent-loggedPct >= 2 || p.Done == p.Total {
				loggedPct = percent
				progressLog(fmt.Sprintf("[updater] Downloading... %.0f%%", percent))
			}
		} else if p.Done-loggedAt >= 8<<20 {
			loggedAt = p.Done
			progressLog(fmt.Sprintf("[updater] Downloading... %d bytes", p.Done))
		}
	}
	// No digest: the signature check after this is what vouches for the bytes.
	open := fetch.HTTP(c, func(ctx context.Context) (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, rawurl, nil)
	})
	if err := fetch.Fetch(ctx, dst, fetch.File{Size: -1}, open, fetch.Options{Progress: progress}); err != nil {
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("download: %w", err)
	}
	progressLog("[updater] Download completed!")
	return dst, nil
}

// Restricts the file extension to a known installer type (per-OS default) so a hostile
// artifact URL can't pick a suffix that flows into msiexec / the OS installer.
func safeInstallerExt(ext string) string {
	switch strings.ToLower(ext) {
	case ".msi", ".exe", ".dmg", ".pkg", ".appimage":
		return ext
	}
	switch runtime.GOOS {
	case "windows":
		return ".msi"
	case "darwin":
		return ".dmg"
	default:
		return ".AppImage"
	}
}

var formatExt = map[string]string{"msi": ".msi", "nsis": ".exe", "dmg": ".dmg", "appimage": ".AppImage"}

func installerExt(path, format string) string {
	if ext, ok := formatExt[format]; ok && filepath.Ext(path) == "" {
		return ext
	}
	return safeInstallerExt(filepath.Ext(path))
}

func (m *UpdaterModule) VerifyEd25519(publicKeyB64, signatureB64 string, payload []byte) error {
	return verifyEd25519(publicKeyB64, signatureB64, payload)
}

func verifyEd25519(publicKeyB64, signatureB64 string, payload []byte) error {
	if signatureB64 == "" {
		return ErrSignatureMissing
	}
	pub, err := base64.StdEncoding.DecodeString(publicKeyB64)
	if err != nil {
		return fmt.Errorf("invalid public key b64: %w", err)
	}
	sig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(signatureB64))
	if err != nil {
		return fmt.Errorf("invalid signature b64: %w", err)
	}
	if len(pub) != ed25519.PublicKeySize {
		return fmt.Errorf("invalid public key size: %d", len(pub))
	}
	// ed25519.Verify is already constant-time; no subtle.ConstantTime needed.
	if !ed25519.Verify(ed25519.PublicKey(pub), payload, sig) {
		return ErrSignatureInvalid
	}
	return nil
}

// Test seam. On darwin/linux the real one self-replaces and os.Exit()s after scheduling a
// relaunch - it does NOT return on success.
var runInstaller = runInstallerKeeping

func RunInstaller(ctx context.Context, path string, elevate bool) error {
	return runInstallerKeeping(ctx, path, elevate, "")
}

func runInstallerKeeping(ctx context.Context, path string, elevate bool, marker string) error {
	switch runtime.GOOS {
	case "windows":
		if env := installEnvNow(); isNSIS(path) && installFormat(env) == "nsis" {
			return runInstallerNSIS(ctx, path, env.exe)
		}
		return runInstallerWindows(ctx, path, elevate)
	case "darwin":
		return runInstallerDarwin(ctx, path, true, marker)
	case "linux":
		return runInstallerLinux(ctx, path, true, marker)
	default:
		return fmt.Errorf("auto-install not supported on %s", runtime.GOOS)
	}
}

func runInstallerNSIS(ctx context.Context, path, running string) error {
	exe, args := installerCommand(path)
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Dir = filepath.Dir(path)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("installer: %w", err)
	}
	if err := startAfterExitWindows(os.Getpid(), running); err != nil {
		logger.Warn(fmt.Sprintf("[updater] update installed; start the app again by hand: %v", err))
		return nil
	}
	logger.Info("[updater] update installed; relaunching")
	os.Exit(0)
	return nil
}

func isNSIS(path string) bool {
	return strings.EqualFold(filepath.Ext(strings.Trim(path, `"`)), ".exe")
}

func runInstallerWindows(ctx context.Context, path string, elevate bool) error {
	exe, args := installerCommand(path)
	if !elevate {
		cmd := exec.CommandContext(ctx, exe, args...)
		cmd.Dir = filepath.Dir(path)
		return msiInstallResult(cmd.Run())
	}
	// Path is interpolated into a PowerShell string; refuse chars that break quoting and inject commands.
	if strings.ContainsAny(path, "'\"`\r\n") {
		return fmt.Errorf("refusing to elevate-install: unsafe characters in installer path %q", path)
	}
	exe, args = installerCommand(`"` + path + `"`)
	return runElevatedInstall(ctx, filepath.Dir(path), elevatedScript(strings.Trim(exe, `"`), strings.Join(args, " "), "RunAs"))
}

func runElevatedInstall(ctx context.Context, dir, script string) error {
	cmd := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-ExecutionPolicy", "Bypass", "-Command", script)
	cmd.Dir = dir
	return msiInstallResult(cmd.Run())
}

// /passive, not the full wizard: msiexec's error boxes are modal and nothing here can
// dismiss them, so a failed install hangs this call until a human finds the window.
// Measured on a corrupt package: the default UI and /qb blocked, /passive answered 1620.
func msiexecArgs(path string) []string {
	return []string{"/i", path, "/passive", "/norestart"}
}

// Without -PassThru, Start-Process exits 0 whatever it ran, so every failed elevated
// install reported success. A refused prompt leaves $p unset, hence the guard.
func elevatedScript(exe, args, verb string) string {
	return fmt.Sprintf(`$p = Start-Process -FilePath "%s" -ArgumentList '%s' -Verb %s -Wait -PassThru; `+
		`if ($null -eq $p) { exit 1601 }; exit $p.ExitCode`, exe, args, verb)
}

// 3010 is what /norestart asks msiexec to answer instead of rebooting, and 1641 is the
// reboot it started: both mean the files are installed.
func msiInstallResult(err error) error {
	if err == nil {
		return nil
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return err
	}
	switch exit.ExitCode() {
	case 3010, 1641:
		logger.Info("[updater] installed; the machine needs a reboot to finish")
		return nil
	}
	return fmt.Errorf("installer failed with exit code %d%s", exit.ExitCode(), msiExitMeaning(exit.ExitCode()))
}

// A bare number sends the user to a search engine; these are the codes they can act on.
func msiExitMeaning(code int) string {
	switch code {
	case 1601:
		return " (the installer could not be started)"
	case 1602:
		return " (cancelled)"
	case 1618:
		return " (another installation is already running - finish it and retry)"
	case 1619, 1620:
		return " (the downloaded package could not be opened)"
	case 1638:
		return " (another version of this app is already installed)"
	}
	return ""
}

func runInstallerDarwin(ctx context.Context, dmgPath string, relaunch bool, marker string) error {
	appPath, err := currentMacAppBundle()
	if err != nil {
		return err
	}

	mount, err := hdiutilAttach(ctx, dmgPath)
	if err != nil {
		return err
	}
	defer hdiutilDetach(mount)

	newApp, err := findAppBundle(mount)
	if err != nil {
		return err
	}

	// The download never carried a quarantine flag (Go's HTTP client does not
	// set one), so Gatekeeper will not look at the new app; this check is the
	// only one between the archive and /Applications. It reads the bundle on
	// the read-only image, which still ends in .app - the staged copy below does
	// not, and codesign does not treat it as a bundle - and ditto copies it
	// signature and all.
	if err := checkMacUpdateSignature(ctx, appPath, newApp); err != nil {
		return fmt.Errorf("refusing the update: %w", err)
	}

	staged := appPath + ".new"
	_ = os.RemoveAll(staged)
	// `ditto` preserves bundle symlinks, code-signing and resource forks.
	if out, derr := exec.CommandContext(ctx, "ditto", newApp, staged).CombinedOutput(); derr != nil {
		return fmt.Errorf("copy new app: %w (%s)", derr, strings.TrimSpace(string(out)))
	}

	backup := appPath + ".old"
	_ = os.RemoveAll(backup)
	if err := os.Rename(appPath, backup); err != nil {
		_ = os.RemoveAll(staged)
		return fmt.Errorf("move current app aside: %w", err)
	}
	if err := os.Rename(staged, appPath); err != nil {
		_ = os.Rename(backup, appPath) // rollback
		return fmt.Errorf("install new app: %w", err)
	}
	if marker == "" {
		_ = os.RemoveAll(backup)
	}

	hdiutilDetach(mount) // explicit: os.Exit below skips the deferred detach
	if !relaunch {
		return nil
	}
	if marker != "" {
		relaunchInstalled(marker, appPath, macRelaunch(appPath, installEnvNow().exe)...)
	} else {
		relaunchAfterExit("open", appPath)
	}
	logger.Info("[updater] update installed; relaunching")
	os.Exit(0)
	return nil
}

func runInstallerLinux(ctx context.Context, newPath string, relaunch bool, marker string) error {
	_ = ctx
	target := currentLinuxAppImage()
	if target == "" {
		return fmt.Errorf("auto-install requires running as an AppImage (the $APPIMAGE path is not set)")
	}
	if err := swapAppImage(newPath, target, marker != ""); err != nil {
		return err
	}
	if !relaunch {
		return nil
	}

	relaunchInstalled(marker, target, target)
	logger.Info("[updater] update installed; relaunching")
	os.Exit(0)
	return nil
}

func swapAppImage(newPath, target string, keepBackup bool) error {
	staged := target + ".new"
	if err := copyFileTo(newPath, staged); err != nil {
		_ = os.Remove(staged)
		return fmt.Errorf("install new AppImage: %w", err)
	}
	_ = os.Chmod(staged, 0o755)

	backup := backupOf(target)
	_ = os.Remove(backup)
	if err := os.Rename(target, backup); err != nil {
		_ = os.Remove(staged)
		return fmt.Errorf("move current AppImage aside: %w", err)
	}
	if err := os.Rename(staged, target); err != nil {
		return errors.Join(fmt.Errorf("install new AppImage: %w", err), os.Rename(backup, target))
	}
	if !keepBackup {
		_ = os.Remove(backup)
	}
	_ = os.Remove(newPath)
	_ = os.Remove(filepath.Dir(newPath))
	return nil
}

// Errors if not running from inside a .app bundle (e.g. a dev build).
func currentMacAppBundle() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if resolved, e := filepath.EvalSymlinks(exe); e == nil {
		exe = resolved
	}
	marker := ".app/Contents/MacOS/"
	if i := strings.Index(exe, marker); i >= 0 {
		return exe[:i+len(".app")], nil
	}
	return "", fmt.Errorf("not running from a .app bundle - cannot self-update (path: %s)", exe)
}

func currentLinuxAppImage() string {
	return installEnvNow().runningAppImage()
}

func hdiutilAttach(ctx context.Context, dmg string) (string, error) {
	out, err := exec.CommandContext(ctx, "hdiutil", "attach", "-nobrowse", "-readonly", dmg).Output()
	if err != nil {
		return "", fmt.Errorf("hdiutil attach: %w", err)
	}
	// The mount point is the last whitespace-separated field that starts with /Volumes/.
	for _, line := range strings.Split(string(out), "\n") {
		if i := strings.Index(line, "/Volumes/"); i >= 0 {
			return strings.TrimRight(line[i:], " \t\r"), nil
		}
	}
	return "", fmt.Errorf("could not determine dmg mount point")
}

func hdiutilDetach(mount string) {
	_ = exec.Command("hdiutil", "detach", "-quiet", mount).Run()
}

func findAppBundle(dir string) (string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	for _, e := range entries {
		if e.IsDir() && strings.HasSuffix(e.Name(), ".app") {
			return filepath.Join(dir, e.Name()), nil
		}
	}
	return "", fmt.Errorf("no .app bundle found in %s", dir)
}

func copyFileTo(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	// The backup is removed right after this returns, so the bytes must be on disk first.
	if err := out.Sync(); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// Detached shell that waits for this process to exit (releasing the single-instance
// lock), then runs the command. Best-effort.
func relaunchAfterExit(args ...string) {
	_, _ = startAfterExit(os.Getpid(), args...)
}

func relaunchInstalled(marker, target string, args ...string) {
	if marker == "" {
		relaunchAfterExit(args...)
		return
	}
	_, _ = startTrial(os.Getpid(), marker, target, args...)
}

func startAfterExit(pid int, args ...string) (*exec.Cmd, error) {
	// Command passed as positional params ("$@"), not interpolated, so no shell
	// injection; only the integer PID is interpolated.
	script := fmt.Sprintf(`while kill -0 %d 2>/dev/null; do sleep 0.2; done; exec "$@"`, pid)
	cmd := exec.Command("sh", append([]string{"-c", script, "sh"}, args...)...)
	closeInheritedOnExec()
	return cmd, cmd.Start()
}

// JS: scorix.invoke("mod:updater:CheckForUpdate", null) - the background check: a version the
// user skipped, or one this copy is not yet in the phased rollout for, reads as no update.
func (m *UpdaterModule) CheckForUpdate(ctx context.Context) (*Result, error) {
	return m.check(ctx, false)
}

func (m *UpdaterModule) checkProvider(ctx context.Context) (*Result, error) {
	if m.provider == nil {
		return nil, fmt.Errorf("update provider not initialized")
	}

	// Check against the floor, not CurrentVersion: a replayed old manifest, its artifact
	// still validly signed, must not downgrade us even if the binary reports a stale CurrentVersion.
	floor := m.rollbackFloor()
	// app.version has no validation rule, so it can arrive empty or unparseable; every
	// comparison then answers "no update", which reads as up to date, not as broken.
	if !semver.IsValid(ensureV(floor)) {
		return nil, fmt.Errorf("updater: version %q is not a semver, so no update can ever compare newer: set app.version", floor)
	}
	res, err := m.lookup(ctx, floor)
	if errors.Is(err, ErrPlatformNotInAppcast) && res != nil {
		if kind, cmd := detectInstall(installEnvNow()); kind == InstallApt && isNewer(res.NewVersion, floor) {
			return &Result{HasUpdate: true, NewVersion: res.NewVersion, Notes: res.Notes, Install: kind, UpdateCommand: cmd}, nil
		}
	}
	if err != nil {
		return res, err
	}

	// Defence in depth: FAIL CLOSED - re-check the floor even if the provider said HasUpdate.
	if res != nil && res.HasUpdate && !isNewer(res.NewVersion, floor) {
		return &Result{HasUpdate: false}, ErrNoUpdate
	}

	if m.cfg.ForceElevate {
		res.Elevate = true
	}
	env := installEnvNow()
	res.Install, res.UpdateCommand = detectInstall(env)
	if res.Format == "msi" && installFormat(env) == "nsis" {
		res.Install = InstallManual
	}

	return res, nil
}

// JS: scorix.invoke("mod:updater:FullUpdate", null)
func (m *UpdaterModule) FullUpdate(ctx context.Context) (*Result, error) {
	res, err := m.check(ctx, true)
	if err != nil {
		return res, err
	}
	if err := selfInstallError(res); err != nil {
		return res, err
	}

	if len(m.publicKeys()) == 0 {
		return res, errUnverified
	}
	localPath, err := m.download(ctx, res)
	if err != nil {
		return res, err
	}
	res.LocalPath = localPath
	installing := true
	defer func() {
		if !installing {
			_ = os.RemoveAll(filepath.Dir(localPath))
			res.LocalPath = ""
		}
	}()

	// Raise the floor BEFORE the installer: RunInstaller may never return, so
	// persisting afterwards is unreliable. Signatures already passed, so committing now is safe.
	prevFloor := m.readFloor()
	m.writeFloor(res.NewVersion)

	logger.Info(fmt.Sprintf("[updater] Running installer at: %s", localPath))
	if err := runInstaller(ctx, localPath, res.Elevate, m.beginTrial(res, prevFloor)); err != nil {
		m.endTrial()
		// It came back and said no, so this version was never installed: leaving the floor
		// up would retire it, and a UAC prompt the user closes lands here.
		m.restoreFloor(prevFloor)
		installing = false // it owns no file either; on success an .exe may still be detaching
		return res, err
	}
	return res, nil
}

func (m *UpdaterModule) Capability() string { return "updater" }

func (m *UpdaterModule) Permissions() module.PermissionSet {
	return module.PermissionSet{
		Atoms: []module.Permission{"updater"},
		Sets:  map[module.Permission][]module.Permission{"shell": {"updater"}},
	}
}

func (m *UpdaterModule) lookup(ctx context.Context, floor string) (*Result, error) {
	format := m.cfg.Format
	if format == "" {
		format = installFormat(installEnvNow())
	}
	if format != "" {
		res, err := m.providerNow().CheckForUpdate(ctx, floor, m.cfg.PlatformKey+"."+format)
		if !errors.Is(err, ErrPlatformNotInAppcast) {
			return res, err
		}
	}
	return m.providerNow().CheckForUpdate(ctx, floor, m.cfg.PlatformKey)
}

func appcastChain(endpoints []string, client *http.Client) UpdateProvider {
	var provs []UpdateProvider
	var labels []string
	for _, u := range endpoints {
		if u = strings.TrimSpace(u); u == "" {
			continue
		}
		provs = append(provs, &AppcastProvider{appcastURL: u, client: client})
		labels = append(labels, u)
	}
	switch len(provs) {
	case 0:
		return NewAppcastProvider("")
	case 1:
		return provs[0]
	default:
		return newChainProvider(provs, labels)
	}
}

func installerCommand(path string) (string, []string) {
	if isNSIS(path) {
		return path, []string{"/S"}
	}
	return "msiexec.exe", msiexecArgs(path)
}

func startInstallerAtQuit(path string, elevate bool, marker string) error {
	switch runtime.GOOS {
	case "windows":
		if strings.ContainsAny(path, "'\"`\r\n") {
			return fmt.Errorf("refusing to install: unsafe characters in installer path %q", path)
		}
		exe, args := installerCommand(path)
		if !elevate || (isNSIS(path) && installFormat(installEnvNow()) == "nsis") {
			cmd := exec.Command(exe, args...)
			cmd.Dir = filepath.Dir(path)
			return cmd.Start()
		}
		qexe, qargs := installerCommand(`"` + path + `"`)
		script := fmt.Sprintf(`Start-Process -FilePath "%s" -ArgumentList '%s' -Verb RunAs`, strings.Trim(qexe, `"`), strings.Join(qargs, " "))
		cmd := exec.Command("powershell.exe", "-NoProfile", "-ExecutionPolicy", "Bypass", "-Command", script)
		cmd.Dir = filepath.Dir(path)
		return cmd.Start()
	case "darwin":
		return runInstallerDarwin(context.Background(), path, false, marker)
	case "linux":
		return runInstallerLinux(context.Background(), path, false, marker)
	}
	return fmt.Errorf("auto-install not supported on %s", runtime.GOOS)
}
