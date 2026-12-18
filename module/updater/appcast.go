package updater

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

type StaticAppcast struct {
	Version   string                      `json:"version"`
	PubDate   string                      `json:"pub_date,omitempty"`
	Notes     string                      `json:"notes,omitempty"`
	Platforms map[string]PlatformArtifact `json:"platforms"`
	// Every copy below MinimumVersion, and every copy at all when Critical, is offered the
	// update past phased rollout and a skipped version.
	MinimumVersion     string `json:"minimum_version,omitempty"`
	Critical           bool   `json:"critical,omitempty"`
	PhasedRolloutHours int    `json:"phased_rollout_hours,omitempty"`
}

type PlatformArtifact struct {
	URLs             []string `json:"urls"` // one per host, tried in order; the artifact need not live where the manifest does
	SignatureBase64  string   `json:"signature,omitempty"`
	WithElevatedTask bool     `json:"with_elevated_task,omitempty"`
	Format           string   `json:"format,omitempty"`
	Signatures       []string `json:"signatures,omitempty"`
}

// DynamicAppcast is the answer of a server that picks the artifact itself, from an endpoint with
// {{current_version}}, {{target}}, {{os}}, {{arch}} or {{format}} in it; 204 means up to date.
type DynamicAppcast struct {
	URLs               []string `json:"urls"`
	Version            string   `json:"version"`
	PubDate            string   `json:"pub_date,omitempty"`
	Notes              string   `json:"notes,omitempty"`
	SignatureBase64    string   `json:"signature,omitempty"`
	Signatures         []string `json:"signatures,omitempty"`
	Format             string   `json:"format,omitempty"`
	WithElevatedTask   bool     `json:"with_elevated_task,omitempty"`
	MinimumVersion     string   `json:"minimum_version,omitempty"`
	Critical           bool     `json:"critical,omitempty"`
	PhasedRolloutHours int      `json:"phased_rollout_hours,omitempty"`
}

type AppcastProvider struct {
	appcastURL string
	client     *http.Client
}

func NewAppcastProvider(url string) *AppcastProvider {
	return &AppcastProvider{appcastURL: url}
}

func (p *AppcastProvider) CheckForUpdate(ctx context.Context, currentVersion, platformKey string) (*Result, error) {
	if p.appcastURL == "" {
		return nil, fmt.Errorf("updater: no appcast endpoint configured")
	}

	endpoint, err := expandEndpoint(p.appcastURL, currentVersion, platformKey)
	if err != nil {
		return nil, err
	}
	client := p.client
	if client == nil {
		client = defaultClient()
	}
	body, err := httpGet(ctx, client, endpoint, nil)
	if err != nil {
		return nil, err
	}
	return readAppcast(body, currentVersion, platformKey)
}

func readAppcast(body []byte, currentVersion, platformKey string) (*Result, error) {
	var stat StaticAppcast
	if json.Unmarshal(body, &stat) == nil && stat.Version != "" && len(stat.Platforms) > 0 {
		plat, ok := stat.Platforms[platformKey]
		if !isNewer(stat.Version, currentVersion) {
			return &Result{HasUpdate: false}, ErrNoUpdate
		}
		if !ok {
			return &Result{NewVersion: stat.Version, Notes: stat.Notes}, fmt.Errorf("%w: %s", ErrPlatformNotInAppcast, platformKey)
		}
		if bad, ok := allAdvertise(plat.URLs, stat.Version); !ok {
			return nil, fmt.Errorf("appcast: manifest offers %s but points at %q", stat.Version, bad)
		}
		return &Result{
			HasUpdate:    true,
			NewVersion:   stat.Version,
			Notes:        stat.Notes,
			ArtifactURLs: plat.URLs,
			SigBase64:    plat.SignatureBase64,
			Elevate:      plat.WithElevatedTask,
			Format:       plat.Format,
			Signatures:   plat.Signatures,
			Critical:     stat.Critical || (stat.MinimumVersion != "" && isNewer(stat.MinimumVersion, currentVersion)),
			PubDate:      stat.PubDate,
			phasedHours:  stat.PhasedRolloutHours,
		}, nil
	}

	var dyn DynamicAppcast
	if json.Unmarshal(body, &dyn) == nil && len(dyn.URLs) > 0 && dyn.Version != "" {
		if !isNewer(dyn.Version, currentVersion) {
			return &Result{HasUpdate: false}, ErrNoUpdate
		}
		if bad, ok := allAdvertise(dyn.URLs, dyn.Version); !ok {
			return nil, fmt.Errorf("appcast: manifest offers %s but points at %q", dyn.Version, bad)
		}
		return &Result{
			HasUpdate:    true,
			NewVersion:   dyn.Version,
			Notes:        dyn.Notes,
			ArtifactURLs: dyn.URLs,
			SigBase64:    dyn.SignatureBase64,
			Signatures:   dyn.Signatures,
			Format:       dyn.Format,
			Elevate:      dyn.WithElevatedTask,
			Critical:     dyn.Critical || (dyn.MinimumVersion != "" && isNewer(dyn.MinimumVersion, currentVersion)),
			PubDate:      dyn.PubDate,
			phasedHours:  dyn.PhasedRolloutHours,
		}, nil
	}

	if stat.Version != "" && len(dyn.URLs) == 0 {
		if !isNewer(stat.Version, currentVersion) {
			return &Result{HasUpdate: false}, ErrNoUpdate
		}
		return &Result{NewVersion: stat.Version, Notes: stat.Notes}, fmt.Errorf("%w: %s", ErrPlatformNotInAppcast, platformKey)
	}

	return nil, ErrUnknownAppcastType
}

func advertisedIn(artifactURL, version string) bool { // the manifest is unsigned, so the signed artifact's filename must claim the offered version: closes the high-version-to-old-artifact swap
	v := strings.TrimSpace(version)
	if v == "" || artifactURL == "" {
		return false
	}
	name := artifactURL
	if i := strings.LastIndexAny(name, "/\\"); i >= 0 {
		name = name[i+1:]
	}
	if i := strings.IndexByte(name, '?'); i >= 0 {
		name = name[:i]
	}
	return strings.Contains(name, v)
}

func allAdvertise(urls []string, version string) (string, bool) { // every host, not any: the client may pick whichever answers, so one stale entry is enough to land a downgrade
	if len(urls) == 0 {
		return "", false
	}
	for _, u := range urls {
		if !advertisedIn(u, version) {
			return u, false
		}
	}
	return "", true
}
