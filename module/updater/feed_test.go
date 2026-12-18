package updater

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
)

func TestAnEndpointIsFilledIn(t *testing.T) {
	got, err := expandEndpoint("https://u.example.com/{{target}}/{{ os }}/{{arch}}?v={{current_version}}&f={{format}}", "1.0.0+b 1", "linux-amd64.appimage")
	if want := "https://u.example.com/linux-amd64/linux/amd64?v=1.0.0%2Bb+1&f=appimage"; err != nil || got != want {
		t.Fatalf("got %q, %v; want %q", got, err, want)
	}
	got, err = expandEndpoint("https://u.example.com/{{current_version}}/x?a={{current_version}}", "1.0 b", "linux-amd64")
	if want := "https://u.example.com/1.0%20b/x?a=1.0+b"; err != nil || got != want {
		t.Fatalf("got %q, %v; want %q", got, err, want)
	}
	if _, err := expandEndpoint("https://u.example.com/{{version}}", "1", "linux-amd64"); err == nil || !strings.Contains(err.Error(), "{{version}}") {
		t.Fatalf("a misspelt placeholder went out as it is: %v", err)
	}
}

func TestAnAuthHostWrittenAsAURLStopsTheApp(t *testing.T) {
	for _, h := range []string{"https://feed.example.com", "feed.example.com/", " "} {
		if err := (&UpdaterModule{cfg: Config{AuthHosts: []string{h}}}).checkEndpoints(); err == nil {
			t.Errorf("auth_hosts %q matches no request, so the feed silently gets no token", h)
		}
	}
	if err := (&UpdaterModule{cfg: Config{AuthHosts: []string{"cdn.example.com:8443"}}}).checkEndpoints(); err != nil {
		t.Fatal(err)
	}
}

func TestABadEndpointStopsTheApp(t *testing.T) {
	for _, e := range []string{"https://u.example.com/{{nope}}", "https://{{target}}.example.com/a"} {
		for _, cfg := range []Config{{Endpoints: []string{e}}, {Channels: map[string][]string{"beta": {e}}}} {
			if err := (&UpdaterModule{cfg: cfg}).checkEndpoints(); err == nil {
				t.Errorf("%+v was accepted", cfg)
			}
		}
	}
}

func TestAServerThatPicksTheArtifactCarriesEveryField(t *testing.T) {
	var asked url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = r.URL.Query()
		if asked.Get("v") == "v2.0.0" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		_, _ = w.Write([]byte(`{"urls":["https://d.example.com/App-2.0.0.AppImage"],"version":"2.0.0","pub_date":"2026-12-01T00:00:00Z",
			"signature":"a","signatures":["b"],"format":"appimage","with_elevated_task":true,"minimum_version":"1.5.0","phased_rollout_hours":24}`))
	}))
	t.Cleanup(srv.Close)
	p := NewAppcastProvider(srv.URL + "/?v={{current_version}}&t={{target}}")
	res, err := p.CheckForUpdate(t.Context(), "v1.0.0", "linux-amd64.appimage")
	if err != nil {
		t.Fatal(err)
	}
	if asked.Get("v") != "v1.0.0" || asked.Get("t") != "linux-amd64" {
		t.Fatalf("the server was asked %v", asked)
	}
	if res.Format != "appimage" || !res.Elevate || !res.Critical || res.PubDate == "" || res.phasedHours != 24 || len(res.Signatures) != 1 {
		t.Fatalf("a field was dropped: %+v", res)
	}
	if _, err := p.CheckForUpdate(t.Context(), "v2.0.0", "linux-amd64"); !errors.Is(err, ErrNoUpdate) {
		t.Fatalf("204 = %v, want no update", err)
	}
}

func bearer(context.Context) (string, error) { return "Bearer s3cret", nil }

func TestTheCredentialReachesOnlyTheFeed(t *testing.T) {
	seen := map[string]string{}
	record := func(name string, next func(w http.ResponseWriter, r *http.Request)) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seen[name] = r.Header.Get("Authorization")
			next(w, r)
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	ok := func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("x")) }
	cdn, named, listed := record("redirect", ok), record("named by the manifest", ok), record("auth_hosts", ok)
	feed := record("feed", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, cdn.URL, http.StatusFound) })
	listedURL, _ := url.Parse(listed.URL)

	m := &UpdaterModule{cfg: Config{Provider: "appcast", Endpoints: []string{feed.URL + "/{{target}}"}, AuthHosts: []string{listedURL.Host}}}
	m.UseAuth(bearer)
	for _, u := range []string{feed.URL, named.URL, listed.URL} {
		if _, err := httpGet(t.Context(), m.feedClient(), u, nil); err != nil {
			t.Fatal(err)
		}
	}
	want := map[string]string{"feed": "Bearer s3cret", "auth_hosts": "Bearer s3cret", "redirect": "", "named by the manifest": ""}
	for name, v := range want {
		if seen[name] != v {
			t.Errorf("%s got Authorization %q, want %q", name, seen[name], v)
		}
	}
}

func TestNoCredentialStopsTheRequest(t *testing.T) {
	asked := false
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { asked = true }))
	t.Cleanup(srv.Close)
	m := &UpdaterModule{cfg: Config{Endpoints: []string{srv.URL}}}
	m.UseAuth(func(context.Context) (string, error) { return "", errors.New("signed out") })
	if _, err := httpGet(t.Context(), m.feedClient(), srv.URL, nil); err == nil || !strings.Contains(err.Error(), "signed out") || asked {
		t.Fatalf("err = %v, asked = %v", err, asked)
	}
}

func TestAPrivateGitHubReleaseUpdates(t *testing.T) {
	selfInstalled(t)
	pub, priv := genKey(t)
	payload := []byte("installer bytes")
	mux := http.NewServeMux()
	guard := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer s3cret" {
				http.NotFound(w, r)
				return
			}
			h(w, r)
		}
	}
	asset := func(body []byte) http.HandlerFunc {
		return guard(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Accept") != "application/octet-stream" {
				_, _ = w.Write([]byte(`{"name":"metadata, not the file"}`))
				return
			}
			_, _ = w.Write(body)
		})
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	manifest := `{"version":"2.0.0","platforms":{"windows-amd64":{"urls":["https://github.com/o/r/releases/download/v2.0.0/App-2.0.0.msi"],"format":"msi","signature":"` +
		base64.StdEncoding.EncodeToString(ed25519.Sign(priv, payload)) + `"}}}`
	mux.HandleFunc("/latest", guard(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"tag_name":"v2.0.0","assets":[{"name":"appcast.json","url":"` + srv.URL + `/assets/1"},{"name":"App-2.0.0.msi","url":"` + srv.URL + `/assets/2"}]}`))
	}))
	mux.HandleFunc("/assets/1", asset([]byte(manifest)))
	mux.HandleFunc("/assets/2", asset(payload))

	m := &UpdaterModule{cfg: Config{Provider: "github", PublicKeyBase64: pub, CurrentVersion: "v1.0.0"}, dataDir: t.TempDir()}
	m.UseAuth(bearer)
	gh := &GitHubProvider{repo: "o/r", apiURL: srv.URL + "/latest"}
	m.provider = gh
	gh.client = m.feedClient()

	res, err := gh.CheckForUpdate(t.Context(), "v1.0.0", "windows-amd64")
	if err != nil {
		t.Fatal(err)
	}
	path, err := m.stage(t.Context(), res)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(path); string(got) != string(payload) {
		t.Fatalf("downloaded %q", got)
	}
}

func TestAnInstallerServedWithoutAnExtensionKeepsItsFormat(t *testing.T) {
	if got := installerExt("/repos/o/r/releases/assets/2", "nsis"); got != ".exe" {
		t.Fatalf("an nsis asset is saved as %q, so msiexec would be handed an exe", got)
	}
	for format, want := range map[string]string{"msi": ".msi", "dmg": ".dmg", "appimage": ".AppImage"} {
		if got := installerExt("/repos/o/r/releases/assets/2", format); got != want {
			t.Errorf("a %s asset is saved as %q", format, got)
		}
	}
	if got := installerExt("/App-2.0.0.msi", "nsis"); got != ".msi" {
		t.Fatalf("the file's own extension lost to the manifest: %q", got)
	}
}

func TestAPerUserWindowsCopyIsRecognised(t *testing.T) {
	nsis := installEnv{goos: "windows", exe: `C:\Users\u\AppData\Local\Programs\App\app.exe`,
		exists: func(p string) bool { return p == `C:\Users\u\AppData\Local\Programs\App\uninstall.exe` }}
	if got := installFormat(nsis); got != "nsis" {
		t.Fatalf("format = %q, so the update would be the msi and land a second copy", got)
	}
	nsis.exists = func(string) bool { return false }
	if got := installFormat(nsis); got != "" {
		t.Fatalf("an msi copy reads as %q", got)
	}
}

func TestAPerUserCopyOfferedOnlyAnMSIIsManual(t *testing.T) {
	env := installEnv{goos: "windows", exe: `C:\u\App\app.exe`, exists: func(p string) bool { return p == `C:\u\App\uninstall.exe` }}
	asInstalled(t, env)
	m := &UpdaterModule{cfg: Config{CurrentVersion: "v1.0.0"}, dataDir: t.TempDir(),
		provider: &fixedProvider{res: &Result{HasUpdate: true, NewVersion: "v2.0.0", Format: "msi"}}}
	res, err := m.check(t.Context(), true)
	if err != nil || res.Install != InstallManual {
		t.Fatalf("install = %+v, %v", res, err)
	}
}
