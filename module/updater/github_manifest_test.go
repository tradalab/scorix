package updater

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func githubStub(t *testing.T, manifest http.HandlerFunc, release githubRelease) (*GitHubProvider, *atomic.Int32) {
	t.Helper()
	var apiCalls atomic.Int32
	m := httptest.NewServer(manifest)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		apiCalls.Add(1)
		_ = json.NewEncoder(w).Encode(release)
	}))
	t.Cleanup(m.Close)
	t.Cleanup(api.Close)
	p := NewGitHubProvider("tradalab/demo")
	p.manifestURL, p.apiURL = m.URL+"/appcast.json", api.URL
	return p, &apiCalls
}

func TestGitHubReadsTheManifestAttachedToTheReleaseBeforeGuessingFromNames(t *testing.T) {
	body, _ := json.Marshal(StaticAppcast{
		Version:        "1.20.0",
		Notes:          "notes",
		MinimumVersion: "1.19.5",
		Platforms: map[string]PlatformArtifact{
			"linux-amd64":     {URLs: []string{"https://x/Demo-1.20.0-linux-amd64.AppImage"}, SignatureBase64: "a", Format: "appimage"},
			"linux-amd64.deb": {URLs: []string{"https://x/demo_1.20.0_amd64.deb"}, SignatureBase64: "d", Format: "deb"},
		},
	})
	p, apiCalls := githubStub(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(body) }, githubRelease{})

	res, err := p.CheckForUpdate(context.Background(), "1.19.0", "linux-amd64.deb")
	if err != nil {
		t.Fatal(err)
	}
	if res.ArtifactURLs[0] != "https://x/demo_1.20.0_amd64.deb" || res.Format != "deb" || res.SigBase64 != "d" {
		t.Errorf("got %+v", res)
	}
	if !res.Critical {
		t.Error("minimum_version above this copy did not make the update critical")
	}
	if apiCalls.Load() != 0 {
		t.Errorf("the releases API was called %d times with a manifest present", apiCalls.Load())
	}
}

func TestGitHubWithoutAManifestFallsBackToTheReleaseAssets(t *testing.T) {
	release := githubRelease{TagName: "v1.20.0", Body: "body", Assets: []githubAsset{
		{Name: "Demo-1.20.0-linux-amd64.AppImage", BrowserDownloadURL: "https://x/a.AppImage"},
	}}
	p, apiCalls := githubStub(t, http.NotFound, release)

	res, err := p.CheckForUpdate(context.Background(), "1.19.0", "linux-amd64")
	if err != nil {
		t.Fatal(err)
	}
	if res.ArtifactURLs[0] != "https://x/a.AppImage" || res.Format != "appimage" || apiCalls.Load() != 1 {
		t.Errorf("got %+v after %d api calls", res, apiCalls.Load())
	}
}

func TestGitHubDoesNotGuessFromNamesWhenTheManifestFailsForAnotherReason(t *testing.T) {
	p, apiCalls := githubStub(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }, githubRelease{})

	_, err := p.CheckForUpdate(context.Background(), "1.19.0", "linux-amd64")
	var status httpStatusError
	if !errors.As(err, &status) || status != http.StatusBadGateway {
		t.Fatalf("err = %v, want the 502", err)
	}
	if apiCalls.Load() != 0 {
		t.Error("a broken manifest fell back to guessing from asset names")
	}
}
