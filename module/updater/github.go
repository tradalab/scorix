package updater

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

type GitHubProvider struct {
	repo        string
	apiURL      string
	manifestURL string
	client      *http.Client
}

const releaseManifest = "appcast.json"

func NewGitHubProvider(repo string) *GitHubProvider {
	return &GitHubProvider{
		repo:        repo,
		apiURL:      fmt.Sprintf("https://api.github.com/repos/%s/releases/latest", repo),
		manifestURL: fmt.Sprintf("https://github.com/%s/releases/latest/download/%s", repo, releaseManifest),
	}
}

type githubRelease struct {
	TagName string        `json:"tag_name"`
	Body    string        `json:"body"`
	Assets  []githubAsset `json:"assets"`
}

type githubAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
	APIURL             string `json:"url"`
}

func (p *GitHubProvider) CheckForUpdate(ctx context.Context, currentVersion, platformKey string) (*Result, error) {
	if p.repo == "" {
		return nil, fmt.Errorf("github_repo not configured")
	}

	if p.client != nil {
		return p.checkPrivate(ctx, currentVersion, platformKey)
	}
	fromManifest, err := NewAppcastProvider(p.manifestURL).CheckForUpdate(ctx, currentVersion, platformKey)
	var status httpStatusError
	if !errors.As(err, &status) || status != http.StatusNotFound {
		return fromManifest, err
	}

	release, err := p.latest(ctx, defaultClient())
	if err != nil {
		return nil, err
	}
	return p.fromAssets(ctx, defaultClient(), release, currentVersion, platformKey)
}

func (p *GitHubProvider) latest(ctx context.Context, c *http.Client) (githubRelease, error) {
	var release githubRelease
	body, err := httpGet(ctx, c, p.apiURL, map[string]string{"Accept": "application/vnd.github.v3+json"})
	if err != nil {
		return release, fmt.Errorf("failed to fetch github releases: %w", err)
	}
	if err := json.Unmarshal(body, &release); err != nil {
		return release, fmt.Errorf("failed to parse github release: %w", err)
	}
	if release.TagName == "" {
		return release, fmt.Errorf("no tag_name found in release")
	}
	return release, nil
}

func (p *GitHubProvider) checkPrivate(ctx context.Context, currentVersion, platformKey string) (*Result, error) {
	release, err := p.latest(ctx, p.client)
	if err != nil {
		return nil, err
	}
	byName := map[string]string{}
	for i, a := range release.Assets {
		byName[a.Name] = a.APIURL
		release.Assets[i].BrowserDownloadURL = a.APIURL
	}
	manifest, ok := byName[releaseManifest]
	if !ok {
		return p.fromAssets(ctx, p.client, release, currentVersion, platformKey)
	}
	body, err := httpGet(ctx, p.client, manifest, binaryAsset)
	if err != nil {
		return nil, fmt.Errorf("fetch %s of release %s: %w", releaseManifest, release.TagName, err)
	}
	res, err := readAppcast(body, currentVersion, platformKey)
	if err != nil || !res.HasUpdate {
		return res, err
	}
	for i, raw := range res.ArtifactURLs {
		name := raw[strings.LastIndexByte(raw, '/')+1:]
		if res.ArtifactURLs[i], ok = byName[name]; !ok {
			return nil, fmt.Errorf("release %s has no asset %q that its %s names", release.TagName, name, releaseManifest)
		}
	}
	return res, nil
}

var binaryAsset = map[string]string{"Accept": "application/octet-stream"}

func (p *GitHubProvider) fromAssets(ctx context.Context, c *http.Client, release githubRelease, currentVersion, platformKey string) (*Result, error) {
	if !isNewer(release.TagName, currentVersion) {
		return &Result{HasUpdate: false}, ErrNoUpdate
	}

	artifact, err := chooseAsset(release.Assets, platformKey, release.TagName)
	if errors.Is(err, ErrPlatformNotInAppcast) {
		return &Result{NewVersion: release.TagName, Notes: release.Body}, err
	}
	if err != nil {
		return nil, err
	}
	artifactName, artifactURL := artifact.Name, artifact.BrowserDownloadURL

	// Sig must be the exact "<artifact>.sig" asset - pairing a different asset's sig could verify the wrong file.
	var sigURL string
	for _, asset := range release.Assets {
		if asset.Name == artifactName+".sig" {
			sigURL = asset.BrowserDownloadURL
			break
		}
	}

	res := &Result{
		HasUpdate:    true,
		NewVersion:   release.TagName,
		Notes:        release.Body,
		ArtifactURLs: []string{artifactURL},
		Format:       assetFormat(artifactName),
		Elevate:      false, // GitHub provider relies on global ForceElevate config for this
	}

	if sigURL != "" {
		sigBody, err := httpGet(ctx, c, sigURL, binaryAsset)
		if err == nil && len(sigBody) > 0 {
			res.SigBase64 = strings.TrimSpace(string(sigBody))
		}
	}

	return res, nil
}

// An asset whose name does not claim the tag's version installs an older build while the
// floor moves up to the new number, leaving the machine below its own floor. Same rule
// `advertisedIn` applies to appcast urls.
func chooseAsset(assets []githubAsset, platformKey, version string) (githubAsset, error) {
	v := strings.TrimPrefix(strings.TrimSpace(version), "v")
	platform, want, _ := strings.Cut(platformKey, ".")
	var best githubAsset
	bestRank := -1
	var wrongVersion string
	for _, a := range assets {
		if strings.HasSuffix(a.Name, ".sig") || !assetMatchesPlatform(a.Name, platform) {
			continue
		}
		format := assetFormat(a.Name)
		rank := formatRank(format, want)
		if rank < 0 {
			continue
		}
		if !advertisedIn(a.Name, v) {
			if wrongVersion == "" {
				wrongVersion = a.Name
			}
			continue
		}
		if bestRank < 0 || rank < bestRank {
			best, bestRank = a, rank
		}
	}
	if bestRank >= 0 {
		return best, nil
	}
	if wrongVersion != "" {
		return githubAsset{}, fmt.Errorf("release %s offers %q, which does not name version %s: refusing", version, wrongVersion, v)
	}
	if want != "" {
		return githubAsset{}, fmt.Errorf("%w: %s", ErrPlatformNotInAppcast, platformKey)
	}
	return githubAsset{}, fmt.Errorf("no asset found matching platform %s in release %s", platformKey, version)
}

var selfInstallOrder = []string{"msi", "nsis", "dmg", "appimage"}

func formatRank(format, want string) int {
	if want != "" {
		if format == want {
			return 0
		}
		return -1
	}
	for i, f := range selfInstallOrder {
		if format == f {
			return i
		}
	}
	if format == "deb" {
		return -1
	}
	return len(selfInstallOrder)
}

func assetFormat(name string) string {
	n := strings.ToLower(name)
	switch {
	case strings.HasSuffix(n, ".msi"):
		return "msi"
	case strings.HasSuffix(n, "-setup.exe"):
		return "nsis"
	case strings.HasSuffix(n, ".dmg"):
		return "dmg"
	case strings.HasSuffix(n, ".appimage"):
		return "appimage"
	case strings.HasSuffix(n, ".deb"):
		return "deb"
	}
	return ""
}

var formatOS = map[string]string{"msi": "windows", "nsis": "windows", "dmg": "darwin", "appimage": "linux", "deb": "linux"}

// Matches an asset filename to platformKey ({GOOS}-{GOARCH}), tolerating packager
// naming variants: macos/win for the OS, x86_64/aarch64 for the arch, "universal" for any darwin arch.
func assetMatchesPlatform(name, platformKey string) bool {
	n := strings.ToLower(name)
	pk := strings.ToLower(platformKey)
	if strings.Contains(n, pk) {
		return true
	}

	os, arch, found := strings.Cut(pk, "-")
	if !found {
		return false
	}

	osTokens := map[string][]string{
		"darwin":  {"darwin", "macos", "osx"},
		"windows": {"windows", "win"},
		"linux":   {"linux"},
	}
	tokens, ok := osTokens[os]
	if !ok {
		tokens = []string{os}
	}
	osMatch := formatOS[assetFormat(strings.TrimSuffix(n, ".sig"))] == os
	for _, t := range tokens {
		if strings.Contains(n, t) {
			osMatch = true
			break
		}
	}
	if !osMatch {
		return false
	}

	archTokens := []string{arch, "universal"}
	switch arch {
	case "amd64":
		archTokens = append(archTokens, "x86_64", "x64")
	case "arm64":
		archTokens = append(archTokens, "aarch64")
	}
	for _, t := range archTokens {
		if strings.Contains(n, t) {
			return true
		}
	}
	return false
}
