package updater

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tradalab/scorix/fetch"
	"github.com/tradalab/scorix/logger"
)

var (
	ErrNothingStaged   = errors.New("updater: no downloaded update to install - call DownloadUpdate first")
	ErrDownloadStalled = errors.New("updater: the download stopped receiving data")
	ErrUnknownChannel  = errors.New("updater: unknown channel")
)

var (
	stallTimeout  = 60 * time.Second
	now           = time.Now
	installAtQuit = startInstallerAtQuit
)

type flowState struct {
	mu            sync.Mutex
	staged        *Result
	cancel        context.CancelFunc
	installOnQuit bool
	observe       func(name string, payload any)
}

type Progress struct {
	Version string `json:"version"`
	Done    int64  `json:"done"`
	Total   int64  `json:"total"`
}

type SkipRequest struct {
	Version string `json:"version"`
}

type ChannelRequest struct {
	Channel string `json:"channel"`
}

type ChannelInfo struct {
	Current   string   `json:"current"`
	Available []string `json:"available"`
}

// JS: scorix.invoke("mod:updater:CheckNow", null) - a check the user asked for: it ignores
// phased rollout and a skipped version.
func (m *UpdaterModule) CheckNow(ctx context.Context) (*Result, error) {
	return m.check(ctx, true)
}

// JS: scorix.invoke("mod:updater:DownloadUpdate", null) - downloads and verifies, then keeps
// the installer for InstallUpdate or InstallOnQuit. Emits mod:updater:progress while it runs.
func (m *UpdaterModule) DownloadUpdate(ctx context.Context) (*Result, error) {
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

	m.flow.mu.Lock()
	if st := m.flow.staged; st != nil && st.NewVersion == res.NewVersion && st.Format == res.Format {
		m.flow.mu.Unlock()
		return st, nil
	}
	m.flow.mu.Unlock()

	path, err := m.download(ctx, res)
	if err != nil {
		return res, err
	}
	res.LocalPath = path
	m.flow.mu.Lock()
	m.flow.staged = res
	m.flow.installOnQuit = false
	m.flow.mu.Unlock()
	m.emit("downloaded", res)
	return res, nil
}

// JS: scorix.invoke("mod:updater:InstallUpdate", null) - installs what DownloadUpdate kept and
// relaunches. Does not return on darwin and linux when it succeeds.
func (m *UpdaterModule) InstallUpdate(ctx context.Context) (*Result, error) {
	res, err := m.takeStaged()
	if err != nil {
		return nil, err
	}
	if err := m.reverify(res); err != nil {
		return res, err
	}
	prev := m.readFloor()
	m.writeFloor(res.NewVersion)
	if err := runInstaller(ctx, res.LocalPath, res.Elevate, m.beginTrial(res, prev)); err != nil {
		m.restoreFloor(prev)
		m.endTrial()
		m.flow.mu.Lock()
		m.flow.staged = res
		m.flow.mu.Unlock()
		return res, err
	}
	return res, nil
}

// JS: scorix.invoke("mod:updater:InstallOnQuit", null) - installs what DownloadUpdate kept when
// the app stops, without relaunching it.
func (m *UpdaterModule) InstallOnQuit(context.Context) error {
	m.flow.mu.Lock()
	defer m.flow.mu.Unlock()
	if m.flow.staged == nil {
		return ErrNothingStaged
	}
	m.flow.installOnQuit = true
	return nil
}

// JS: scorix.invoke("mod:updater:Cancel", null) - stops a running DownloadUpdate; what was
// downloaded so far is kept and resumed next time.
func (m *UpdaterModule) Cancel(context.Context) error {
	m.flow.mu.Lock()
	defer m.flow.mu.Unlock()
	if m.flow.cancel != nil {
		m.flow.cancel()
	}
	return nil
}

// JS: scorix.invoke("mod:updater:SkipVersion", {version}) - CheckForUpdate stays quiet about
// this version unless it is critical; CheckNow still reports it.
func (m *UpdaterModule) SkipVersion(_ context.Context, in SkipRequest) error {
	v := strings.TrimSpace(in.Version)
	if v == "" {
		return m.removeState("updater_skip")
	}
	return m.writeState("updater_skip", v)
}

// JS: scorix.invoke("mod:updater:SetChannel", {channel}) - "" is the default channel. A copy on
// a newer build than the channel offers stays on it: the update floor never moves down.
func (m *UpdaterModule) SetChannel(_ context.Context, in ChannelRequest) error {
	c := strings.TrimSpace(in.Channel)
	if c == "" {
		return m.removeState("updater_channel")
	}
	if _, ok := m.cfg.Channels[c]; !ok || m.cfg.Provider == "github" {
		return fmt.Errorf("%w %q", ErrUnknownChannel, c)
	}
	return m.writeState("updater_channel", c)
}

// JS: scorix.invoke("mod:updater:Channel", null)
func (m *UpdaterModule) Channel(context.Context) (*ChannelInfo, error) {
	info := &ChannelInfo{Current: m.channel(), Available: []string{}}
	for name := range m.cfg.Channels {
		info.Available = append(info.Available, name)
	}
	sort.Strings(info.Available)
	return info, nil
}

func (m *UpdaterModule) OnStop() error {
	m.settleTrial()
	m.flow.mu.Lock()
	staged, due := m.flow.staged, m.flow.installOnQuit
	m.flow.staged, m.flow.installOnQuit = nil, false
	m.flow.mu.Unlock()
	if staged == nil || !due {
		return nil
	}
	if err := m.reverify(staged); err != nil {
		logger.Info(fmt.Sprintf("[updater] install on quit refused: %v", err))
		return err
	}
	if err := installAtQuit(staged.LocalPath, staged.Elevate, m.beginTrial(staged, m.readFloor())); err != nil {
		m.endTrial()
		logger.Info(fmt.Sprintf("[updater] install on quit failed: %v", err))
		return err
	}
	logger.Info("[updater] update installed on quit")
	return nil
}

func (m *UpdaterModule) download(ctx context.Context, res *Result) (string, error) {
	m.flow.mu.Lock()
	if m.flow.cancel != nil {
		m.flow.mu.Unlock()
		return "", errors.New("updater: a download is already running")
	}
	dctx, cancel := context.WithCancel(ctx)
	m.flow.cancel = cancel
	m.flow.mu.Unlock()
	defer func() {
		cancel()
		m.flow.mu.Lock()
		m.flow.cancel = nil
		m.flow.mu.Unlock()
	}()
	return m.stage(dctx, res)
}

func (m *UpdaterModule) reverify(res *Result) error {
	data, err := os.ReadFile(res.LocalPath)
	if err != nil {
		return fmt.Errorf("updater: read downloaded artifact: %w", err)
	}
	if err := m.verifyAny(res, data); err != nil {
		_ = os.Remove(res.LocalPath)
		return fmt.Errorf("updater: the downloaded installer changed since it was verified (refusing to install): %w", err)
	}
	return nil
}

func (m *UpdaterModule) check(ctx context.Context, manual bool) (*Result, error) {
	res, err := m.checkProvider(ctx)
	if err != nil || res == nil || !res.HasUpdate {
		return res, err
	}
	res.Channel = m.channel()
	if manual {
		return res, nil
	}
	if failed := m.readState(failedFile); failed != "" && ensureV(failed) == ensureV(res.NewVersion) {
		return &Result{HasUpdate: false, NewVersion: res.NewVersion, Notes: res.Notes}, ErrNoUpdate
	}
	if res.Critical {
		return res, nil
	}
	if skip := m.readState("updater_skip"); skip != "" && ensureV(skip) == ensureV(res.NewVersion) {
		return &Result{HasUpdate: false, NewVersion: res.NewVersion, Notes: res.Notes}, ErrNoUpdate
	}
	if !m.inRollout(res) {
		return &Result{HasUpdate: false, NewVersion: res.NewVersion, Notes: res.Notes}, ErrNoUpdate
	}
	return res, nil
}

func (m *UpdaterModule) inRollout(res *Result) bool {
	if res.phasedHours <= 0 {
		return true
	}
	published, err := time.Parse(time.RFC3339, res.PubDate)
	if err != nil {
		return true
	}
	share := now().Sub(published).Hours() / float64(res.phasedHours)
	if share >= 1 {
		return true
	}
	return float64(m.bucket()) < share*100
}

func (m *UpdaterModule) bucket() int {
	if v, err := strconv.Atoi(m.readState("updater_bucket")); err == nil && v >= 0 && v < 100 {
		return v
	}
	var b [8]byte
	_, _ = rand.Read(b[:])
	v := int(binary.BigEndian.Uint64(b[:]) % 100)
	_ = m.writeState("updater_bucket", strconv.Itoa(v))
	return v
}

func (m *UpdaterModule) channel() string {
	c := m.readState("updater_channel")
	if _, ok := m.cfg.Channels[c]; !ok {
		return ""
	}
	return c
}

func (m *UpdaterModule) providerNow() UpdateProvider {
	if c := m.channel(); c != "" && m.cfg.Provider != "github" {
		return appcastChain(m.cfg.Channels[c], m.feedClient())
	}
	return m.provider
}

func selfInstallError(res *Result) error {
	if !res.HasUpdate {
		return ErrNoUpdate
	}
	if res.Install == InstallApt {
		return fmt.Errorf("%w: %s", ErrInstalledByApt, res.UpdateCommand)
	}
	if res.Install == InstallManual || (res.Format != "" && !selfInstallable(res.Format)) {
		return ErrCannotSelfUpdate
	}
	return nil
}

var errUnverified = errors.New("updater: refusing to run an unverified update - set modules.updater.public_key_base_64 and sign releases with `scorix appcast`")

func (m *UpdaterModule) publicKeys() []string {
	var out []string
	for _, k := range append([]string{m.cfg.PublicKeyBase64}, m.cfg.PublicKeysBase64...) {
		if k = strings.TrimSpace(k); k != "" {
			out = append(out, k)
		}
	}
	return out
}

func (m *UpdaterModule) verifyAny(res *Result, data []byte) error {
	sigs := append([]string{res.SigBase64}, res.Signatures...)
	var last error = ErrSignatureMissing
	for _, key := range m.publicKeys() {
		for _, sig := range sigs {
			if strings.TrimSpace(sig) == "" {
				continue
			}
			if last = verifyEd25519(key, sig, data); last == nil {
				return nil
			}
		}
	}
	return last
}

func (m *UpdaterModule) takeStaged() (*Result, error) {
	m.flow.mu.Lock()
	defer m.flow.mu.Unlock()
	res := m.flow.staged
	if res == nil {
		return nil, ErrNothingStaged
	}
	if _, err := os.Stat(res.LocalPath); err != nil {
		m.flow.staged = nil
		return nil, ErrNothingStaged
	}
	m.flow.staged, m.flow.installOnQuit = nil, false
	return res, nil
}

func (m *UpdaterModule) cacheRoot() string {
	if m.dataDir != "" {
		return filepath.Join(m.dataDir, "updates")
	}
	if p := m.floorPath(); p != "" {
		return filepath.Join(filepath.Dir(p), "updates")
	}
	return ""
}

func (m *UpdaterModule) stage(ctx context.Context, res *Result) (string, error) {
	if len(res.ArtifactURLs) == 0 {
		return "", fmt.Errorf("updater: manifest names no artifact url")
	}
	root := m.cacheRoot()
	if root == "" {
		return "", errors.New("updater: no data dir to keep the download in")
	}
	name := ensureV(res.NewVersion) + "-" + strings.TrimSpace(res.Format)
	dir := filepath.Join(root, sanitize(name))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create update dir: %w", err)
	}
	_ = os.Chmod(dir, 0o700)
	u, err := url.Parse(res.ArtifactURLs[0])
	if err != nil {
		return "", fmt.Errorf("parse url: %w", err)
	}
	dst := filepath.Join(dir, "installer"+installerExt(u.Path, res.Format))

	var errs []error
	ok := false
	if _, err := os.Stat(dst); err == nil {
		ok = true
	}
	for _, raw := range res.ArtifactURLs {
		if ok {
			break
		}
		if err := m.fetchTo(ctx, raw, dst, res.NewVersion); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", raw, err))
			if ctx.Err() != nil {
				return "", errors.Join(append(errs, ctx.Err())...)
			}
			continue
		}
		ok = true
	}
	if !ok {
		return "", errors.Join(errs...)
	}

	data, err := os.ReadFile(dst)
	if err != nil {
		return "", fmt.Errorf("updater: read downloaded artifact: %w", err)
	}
	if err := m.verifyAny(res, data); err != nil {
		_ = os.Remove(dst)
		return "", fmt.Errorf("updater: signature verification failed (refusing to install): %w", err)
	}
	m.sweepCache(dir)
	return dst, nil
}

func (m *UpdaterModule) fetchTo(ctx context.Context, rawurl, dst, version string) error {
	if err := checkSecureURL(rawurl); err != nil {
		return err
	}
	sctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	watchdog := time.AfterFunc(stallTimeout, func() { stop(ErrDownloadStalled) })
	defer watchdog.Stop()

	var lastEmit time.Time
	progress := func(p fetch.Progress) {
		watchdog.Reset(stallTimeout)
		if t := now(); t.Sub(lastEmit) >= 250*time.Millisecond || (p.Total > 0 && p.Done == p.Total) {
			lastEmit = t
			m.emit("progress", Progress{Version: version, Done: p.Done, Total: p.Total})
		}
	}
	c := m.authorized(downloadClient())
	open := fetch.HTTP(c, func(ctx context.Context) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawurl, nil)
		if err == nil {
			req.Header.Set("Accept", binaryAsset["Accept"])
		}
		return req, err
	})
	err := fetch.Fetch(sctx, dst, fetch.File{Size: -1}, open, fetch.Options{Progress: progress})
	if cause := context.Cause(sctx); err != nil && errors.Is(cause, ErrDownloadStalled) {
		return ErrDownloadStalled
	}
	return err
}

func (m *UpdaterModule) sweepCache(keep string) {
	root := filepath.Dir(keep)
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, e := range entries {
		if p := filepath.Join(root, e.Name()); p != keep {
			_ = os.RemoveAll(p)
		}
	}
}

func (m *UpdaterModule) emit(name string, payload any) {
	if m.flow.observe != nil {
		m.flow.observe(name, payload)
	}
	if m.ipc == nil {
		return
	}
	_ = m.ipc.EmitEvent(context.Background(), name, payload)
}

func (m *UpdaterModule) statePath(name string) string {
	if m.dataDir != "" {
		return filepath.Join(m.dataDir, name)
	}
	if p := m.floorPath(); p != "" {
		return filepath.Join(filepath.Dir(p), name)
	}
	return ""
}

func (m *UpdaterModule) readState(name string) string {
	p := m.statePath(name)
	if p == "" {
		return ""
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func (m *UpdaterModule) writeState(name, value string) error {
	p := m.statePath(name)
	if p == "" {
		return errors.New("updater: no data dir to keep the setting in")
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	return os.WriteFile(p, []byte(value), 0o600)
}

func (m *UpdaterModule) removeState(name string) error {
	p := m.statePath(name)
	if p == "" {
		return nil
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func sanitize(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '.' || r == '-' || r == '_' || (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
			return r
		}
		return '_'
	}, s)
}
