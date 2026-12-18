package updater

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type staged struct {
	m        *UpdaterModule
	payload  []byte
	requests *atomic.Int32
}

func selfInstalled(t *testing.T) {
	t.Helper()
	asInstalled(t, installEnv{goos: "windows", exe: `C:\Program Files\App\app.exe`, exists: func(string) bool { return false }})
}

func offered(t *testing.T, handler func(payload []byte, n int32) http.HandlerFunc, mutate func(*Result)) staged {
	t.Helper()
	selfInstalled(t)
	pubB64, priv := genKey(t)
	payload := bytes.Repeat([]byte("installer "), 4000)
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler(payload, n.Add(1))(w, r)
	}))
	t.Cleanup(srv.Close)
	res := &Result{
		HasUpdate:    true,
		NewVersion:   "v2.0.0",
		ArtifactURLs: []string{srv.URL + "/App-2.0.0.msi"},
		SigBase64:    base64.StdEncoding.EncodeToString(ed25519.Sign(priv, payload)),
		Install:      InstallSelf,
	}
	if mutate != nil {
		mutate(res)
	}
	m := &UpdaterModule{cfg: Config{PublicKeyBase64: pubB64, CurrentVersion: "v1.0.0"}, dataDir: t.TempDir()}
	m.provider = &fixedProvider{res: res}
	return staged{m: m, payload: payload, requests: &n}
}

func serveAll(payload []byte, _ int32) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "a.msi", time.Time{}, bytes.NewReader(payload))
	}
}

func TestTheDownloadClientHasNoOverallTimeout(t *testing.T) {
	c := downloadClient()
	if c.Timeout != 0 {
		t.Fatalf("timeout %v caps how long an installer may take to arrive", c.Timeout)
	}
	if tr, ok := c.Transport.(*http.Transport); !ok || tr.ResponseHeaderTimeout == 0 {
		t.Fatal("a server that never answers would hang the download")
	}
	if c.CheckRedirect == nil {
		t.Fatal("redirects are not checked for https")
	}
}

func TestAStalledDownloadStopsAndTheNextAttemptResumes(t *testing.T) {
	old := stallTimeout
	stallTimeout = 200 * time.Millisecond
	t.Cleanup(func() { stallTimeout = old })

	var ranges []string
	var mu sync.Mutex
	s := offered(t, func(payload []byte, n int32) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			ranges = append(ranges, r.Header.Get("Range"))
			mu.Unlock()
			if n == 1 {
				w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
				_, _ = w.Write(payload[:10000])
				w.(http.Flusher).Flush()
				<-r.Context().Done()
				return
			}
			http.ServeContent(w, r, "a.msi", time.Time{}, bytes.NewReader(payload))
		}
	}, nil)

	if _, err := s.m.DownloadUpdate(context.Background()); !errors.Is(err, ErrDownloadStalled) {
		t.Fatalf("err = %v, want ErrDownloadStalled", err)
	}
	res, err := s.m.DownloadUpdate(context.Background())
	if err != nil {
		t.Fatalf("second attempt: %v", err)
	}
	got, _ := os.ReadFile(res.LocalPath)
	if !bytes.Equal(got, s.payload) {
		t.Fatal("resumed file differs from the artifact")
	}
	mu.Lock()
	defer mu.Unlock()
	if last := ranges[len(ranges)-1]; last != "bytes=10000-" {
		t.Fatalf("second attempt asked for %q, want a resume from byte 10000 (all: %v)", last, ranges)
	}
}

func TestDownloadReportsProgressAndThenDownloaded(t *testing.T) {
	s := offered(t, serveAll, nil)
	var mu sync.Mutex
	var events []string
	var last Progress
	s.m.flow.observe = func(name string, payload any) {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, name)
		if p, ok := payload.(Progress); ok {
			last = p
		}
	}
	if _, err := s.m.DownloadUpdate(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(events) < 2 || events[len(events)-1] != "downloaded" || events[0] != "progress" {
		t.Fatalf("events = %v", events)
	}
	if last.Done != int64(len(s.payload)) || last.Version != "v2.0.0" {
		t.Fatalf("last progress = %+v", last)
	}
}

func TestInstallUpdateRunsWhatWasDownloaded(t *testing.T) {
	s := offered(t, serveAll, nil)
	res, err := s.m.DownloadUpdate(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var handed string
	old := runInstaller
	runInstaller = func(_ context.Context, path string, _ bool, _ string) error { handed = path; return nil }
	t.Cleanup(func() { runInstaller = old })
	if _, err := s.m.InstallUpdate(context.Background()); err != nil {
		t.Fatal(err)
	}
	if handed != res.LocalPath || s.m.readFloor() != "v2.0.0" {
		t.Fatalf("installer got %q (want %q), floor %q", handed, res.LocalPath, s.m.readFloor())
	}
	if _, err := s.m.InstallUpdate(context.Background()); !errors.Is(err, ErrNothingStaged) {
		t.Fatalf("a second install = %v", err)
	}
}

func TestAnInstallThatFailsKeepsTheDownloadForARetry(t *testing.T) {
	s := offered(t, serveAll, nil)
	if _, err := s.m.DownloadUpdate(context.Background()); err != nil {
		t.Fatal(err)
	}
	old := runInstaller
	runInstaller = func(context.Context, string, bool, string) error { return errors.New("user cancelled") }
	t.Cleanup(func() { runInstaller = old })
	if _, err := s.m.InstallUpdate(context.Background()); err == nil {
		t.Fatal("failure reported as success")
	}
	if s.m.readFloor() != "" {
		t.Fatal("floor raised for a version never installed")
	}
	if _, err := s.m.DownloadUpdate(context.Background()); err != nil || s.requests.Load() != 1 {
		t.Fatalf("retry downloaded again (%d requests): %v", s.requests.Load(), err)
	}
}

func TestInstallOnQuitInstallsOnlyWhenAsked(t *testing.T) {
	s := offered(t, serveAll, nil)
	if err := s.m.InstallOnQuit(context.Background()); !errors.Is(err, ErrNothingStaged) {
		t.Fatalf("nothing downloaded yet: %v", err)
	}
	if _, err := s.m.DownloadUpdate(context.Background()); err != nil {
		t.Fatal(err)
	}
	var ran string
	old := installAtQuit
	installAtQuit = func(path string, _ bool, _ string) error { ran = path; return nil }
	t.Cleanup(func() { installAtQuit = old })

	if err := s.m.OnStop(); err != nil || ran != "" {
		t.Fatalf("installed at quit without being asked: %q %v", ran, err)
	}
	if _, err := s.m.DownloadUpdate(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := s.m.InstallOnQuit(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := s.m.OnStop(); err != nil || ran == "" {
		t.Fatalf("ran %q, err %v", ran, err)
	}
	if f := s.m.readFloor(); f != "" {
		t.Fatalf("floor %q raised before anyone knows the installer finished; a refused UAC prompt would retire the version", f)
	}
}

func TestCancelStopsADownloadAndKeepsWhatArrived(t *testing.T) {
	started := make(chan struct{})
	s := offered(t, func(payload []byte, n int32) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			_, _ = w.Write(payload[:5000])
			w.(http.Flusher).Flush()
			if n == 1 {
				close(started)
			}
			<-r.Context().Done()
		}
	}, nil)
	done := make(chan error, 1)
	go func() { _, err := s.m.DownloadUpdate(context.Background()); done <- err }()
	<-started
	time.Sleep(50 * time.Millisecond)
	if err := s.m.Cancel(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Cancel did not stop the download")
	}
	parts, _ := filepathGlob(s.m.cacheRoot(), "*/*.part")
	if len(parts) != 1 {
		t.Fatalf("partial download not kept: %v", parts)
	}
}

func TestASkippedVersionIsQuietUnlessAskedOrCritical(t *testing.T) {
	s := offered(t, serveAll, nil)
	if err := s.m.SkipVersion(context.Background(), SkipRequest{Version: "2.0.0"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.m.CheckForUpdate(context.Background()); !errors.Is(err, ErrNoUpdate) {
		t.Fatalf("background check of a skipped version = %v", err)
	}
	if res, err := s.m.CheckNow(context.Background()); err != nil || !res.HasUpdate {
		t.Fatalf("a check the user asked for hid the skipped version: %+v %v", res, err)
	}
	s.m.provider.(*fixedProvider).res.Critical = true
	if res, err := s.m.CheckForUpdate(context.Background()); err != nil || !res.HasUpdate {
		t.Fatalf("a critical update was skipped: %+v %v", res, err)
	}
	_ = s.m.SkipVersion(context.Background(), SkipRequest{})
	s.m.provider.(*fixedProvider).res.Critical = false
	if res, err := s.m.CheckForUpdate(context.Background()); err != nil || !res.HasUpdate {
		t.Fatalf("clearing the skip did not bring it back: %+v %v", res, err)
	}
}

func TestPhasedRolloutOffersBucketsAsTheWindowOpens(t *testing.T) {
	pub := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	oldNow := now
	t.Cleanup(func() { now = oldNow })
	s := offered(t, serveAll, func(r *Result) { r.PubDate = pub.Format(time.RFC3339); r.phasedHours = 100 })

	for _, c := range []struct {
		bucket  string
		elapsed time.Duration
		want    bool
	}{
		{"10", 5 * time.Hour, false},
		{"10", 11 * time.Hour, true},
		{"90", 50 * time.Hour, false},
		{"90", 100 * time.Hour, true},
	} {
		_ = s.m.writeState("updater_bucket", c.bucket)
		now = func() time.Time { return pub.Add(c.elapsed) }
		res, err := s.m.CheckForUpdate(context.Background())
		if got := err == nil && res.HasUpdate; got != c.want {
			t.Errorf("bucket %s after %v: offered=%v, want %v", c.bucket, c.elapsed, got, c.want)
		}
	}
	now = func() time.Time { return pub.Add(time.Hour) }
	if res, err := s.m.CheckNow(context.Background()); err != nil || !res.HasUpdate {
		t.Fatal("a check the user asked for waited for the rollout")
	}
}

func TestABucketIsChosenOnceAndKept(t *testing.T) {
	m := &UpdaterModule{dataDir: t.TempDir()}
	first := m.bucket()
	for range 5 {
		if m.bucket() != first {
			t.Fatal("bucket changed between checks")
		}
	}
	if first < 0 || first > 99 {
		t.Fatalf("bucket %d", first)
	}
}

func TestMinimumVersionMakesTheUpdateCritical(t *testing.T) {
	for name, c := range map[string]struct {
		manifest StaticAppcast
		want     bool
	}{
		"below minimum": {StaticAppcast{MinimumVersion: "1.5.0"}, true},
		"at minimum":    {StaticAppcast{MinimumVersion: "1.0.0"}, false},
		"critical flag": {StaticAppcast{Critical: true}, true},
	} {
		c.manifest.Version = "2.0.0"
		c.manifest.Platforms = map[string]PlatformArtifact{"linux-amd64": {URLs: []string{"https://cdn/App-2.0.0.AppImage"}}}
		srv := serveManifest(t, c.manifest)
		res, err := NewAppcastProvider(srv.URL).CheckForUpdate(context.Background(), "1.0.0", "linux-amd64")
		if err != nil || res.Critical != c.want {
			t.Errorf("%s: critical=%v err=%v, want %v", name, res.Critical, err, c.want)
		}
	}
}

func TestAChannelReadsItsOwnEndpoints(t *testing.T) {
	selfInstalled(t)
	beta := serveManifest(t, StaticAppcast{Version: "3.0.0-beta.1", Platforms: map[string]PlatformArtifact{
		"windows-amd64": {URLs: []string{"https://cdn/App-3.0.0-beta.1.msi"}},
	}})
	m := &UpdaterModule{
		cfg:     Config{CurrentVersion: "2.0.0", PlatformKey: "windows-amd64", Channels: map[string][]string{"beta": {beta.URL}}},
		dataDir: t.TempDir(),
	}
	m.provider = &fixedProvider{res: &Result{HasUpdate: false}}
	if err := m.SetChannel(context.Background(), ChannelRequest{Channel: "nightly"}); !errors.Is(err, ErrUnknownChannel) {
		t.Fatalf("an undeclared channel = %v", err)
	}
	if err := m.SetChannel(context.Background(), ChannelRequest{Channel: "beta"}); err != nil {
		t.Fatal(err)
	}
	res, err := m.CheckNow(context.Background())
	if err != nil || res.NewVersion != "3.0.0-beta.1" || res.Channel != "beta" {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
	info, _ := m.Channel(context.Background())
	if info.Current != "beta" || strings.Join(info.Available, ",") != "beta" {
		t.Fatalf("info = %+v", info)
	}
	_ = m.SetChannel(context.Background(), ChannelRequest{})
	if c := m.channel(); c != "" {
		t.Fatalf("channel %q after going back to the default", c)
	}
}

func TestARotatedKeyIsAcceptedThroughItsExtraSignature(t *testing.T) {
	oldPub, oldPriv := genKey(t)
	newPub, newPriv := genKey(t)
	_, strangerPriv := genKey(t)
	data := []byte("installer")
	sig := func(k ed25519.PrivateKey) string { return base64.StdEncoding.EncodeToString(ed25519.Sign(k, data)) }

	beforeRotation := &UpdaterModule{cfg: Config{PublicKeyBase64: oldPub}}
	afterRotation := &UpdaterModule{cfg: Config{PublicKeyBase64: newPub, PublicKeysBase64: []string{oldPub}}}
	dual := &Result{SigBase64: sig(oldPriv), Signatures: []string{sig(newPriv)}}

	if err := beforeRotation.verifyAny(dual, data); err != nil {
		t.Errorf("a copy from before the rotation refused a release carrying the old signature: %v", err)
	}
	if err := afterRotation.verifyAny(&Result{SigBase64: sig(newPriv)}, data); err != nil {
		t.Errorf("new key refused: %v", err)
	}
	if err := afterRotation.verifyAny(&Result{SigBase64: sig(strangerPriv), Signatures: []string{sig(strangerPriv)}}, data); err == nil {
		t.Error("a signature from no trusted key was accepted")
	}
	if err := afterRotation.verifyAny(&Result{}, data); err == nil {
		t.Error("an unsigned artifact was accepted")
	}
}

func TestAnNsisInstallerRunsSilentlyNotThroughMsiexec(t *testing.T) {
	if exe, args := installerCommand(`C:\t\installer.exe`); exe != `C:\t\installer.exe` || strings.Join(args, " ") != "/S" {
		t.Fatalf("nsis = %s %v", exe, args)
	}
	if exe, _ := installerCommand(`C:\t\installer.msi`); exe != "msiexec.exe" {
		t.Fatalf("msi = %s", exe)
	}
}

func filepathGlob(root, pattern string) ([]string, error) {
	return filepath.Glob(root + string(os.PathSeparator) + pattern)
}

func TestFullUpdateGivesUpOnAStalledDownload(t *testing.T) {
	old := stallTimeout
	stallTimeout = 200 * time.Millisecond
	t.Cleanup(func() { stallTimeout = old })
	s := offered(t, func(payload []byte, _ int32) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			_, _ = w.Write(payload[:100])
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}
	}, nil)
	done := make(chan error, 1)
	go func() { _, err := s.m.FullUpdate(context.Background()); done <- err }()
	select {
	case err := <-done:
		if !errors.Is(err, ErrDownloadStalled) {
			t.Fatalf("err = %v, want ErrDownloadStalled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("FullUpdate hung on a server that stopped sending")
	}
}

func TestAStagedInstallerChangedOnDiskIsRefused(t *testing.T) {
	s := offered(t, serveAll, nil)
	res, err := s.m.DownloadUpdate(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(res.LocalPath, []byte("swapped"), 0o600); err != nil {
		t.Fatal(err)
	}
	ran := false
	old := runInstaller
	runInstaller = func(context.Context, string, bool, string) error { ran = true; return nil }
	t.Cleanup(func() { runInstaller = old })
	if _, err := s.m.InstallUpdate(context.Background()); err == nil || ran {
		t.Fatalf("a changed installer ran: err=%v ran=%v", err, ran)
	}

	res, err = s.m.DownloadUpdate(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(res.LocalPath, []byte("swapped"), 0o600)
	_ = s.m.InstallOnQuit(context.Background())
	quit := false
	oldQ := installAtQuit
	installAtQuit = func(string, bool, string) error { quit = true; return nil }
	t.Cleanup(func() { installAtQuit = oldQ })
	if err := s.m.OnStop(); err == nil || quit {
		t.Fatalf("a changed installer ran at quit: err=%v ran=%v", err, quit)
	}
}
