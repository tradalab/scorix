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
}

func (p *GitHubProvider) CheckForUpdate(ctx context.Context, currentVersion, platformKey string) (*Result, error) {
	if p.repo == "" {
		return nil, fmt.Errorf("github_repo not configured")
	}

	fromManifest, err := NewAppcastProvider(p.manifestURL).CheckForUpdate(ctx, currentVersion, platformKey)
	var status httpStatusError
	if !errors.As(err, &status) || status != http.StatusNotFound {
		return fromManifest, err
	}

	apiURL := p.apiURL

	headers := map[string]string{
		"Accept": "application/vnd.github.v3+json",
	}

	body, err := httpGet(ctx, defaultClient(), apiURL, headers)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch github releases: %w", err)
	}

	var release githubRelease
	if err := json.Unmarshal(body, &release); err != nil {
		return nil, fmt.Errorf("failed to parse github release: %w", err)
	}

	if release.TagName == "" {
		return nil, fmt.Errorf("no tag_name found in release")
	}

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
		sigBody, err := httpGet(ctx, defaultClient(), sigURL, nil)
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
