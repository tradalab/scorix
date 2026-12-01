package runner

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"golang.org/x/mod/semver"
)

// UpdateConfig is the optional `package.update` block driving `scorix appcast`:
// Ed25519-sign artifacts, write SHA256SUMS and an appcast.json for the updater.
type UpdateConfig struct {
	Appcast    bool   `yaml:"appcast"`      // emit appcast.json
	BaseURL    string `yaml:"base_url"`     // artifacts are served under this URL
	SignKeyEnv string `yaml:"sign_key_env"` // env -> base64 Ed25519 private key
	Checksums  bool   `yaml:"checksums"`    // emit SHA256SUMS
	Elevate    bool   `yaml:"elevate"`      // with_elevated_task for windows entries
	Notes      string `yaml:"notes"`        // optional release notes
	// Each env names another Ed25519 private key; its signature goes in `signatures`, so copies
	// that trust only the new key during a rotation can still verify.
	SignKeyEnvs        []string `yaml:"sign_key_envs"`
	MinimumVersion     string   `yaml:"minimum_version"`      // copies below it treat the update as critical
	Critical           bool     `yaml:"critical"`             // offered to everyone at once, past rollout and skip
	PhasedRolloutHours int      `yaml:"phased_rollout_hours"` // background checks reach every copy over this many hours
}

// Mirrors module/updater StaticAppcast/PlatformArtifact.
type staticAppcast struct {
	Version   string                      `json:"version"`
	PubDate   string                      `json:"pub_date,omitempty"`
	Notes     string                      `json:"notes,omitempty"`
	Platforms map[string]platformArtifact `json:"platforms"`

	MinimumVersion     string `json:"minimum_version,omitempty"`
	Critical           bool   `json:"critical,omitempty"`
	PhasedRolloutHours int    `json:"phased_rollout_hours,omitempty"`
}

type platformArtifact struct {
	URLs             []string `json:"urls"`
	SignatureBase64  string   `json:"signature,omitempty"`
	WithElevatedTask bool     `json:"with_elevated_task,omitempty"`
	Format           string   `json:"format,omitempty"`
	Signatures       []string `json:"signatures,omitempty"`
}

type AppcastOptions struct {
	Dir          string
	ArtifactsDir string
	BaseURLs     []string  // every host serving the artifacts, so the updater can fall back per host; overrides package.update.base_url
	JSONOut      io.Writer // non-nil switches the result to one JSON document on this writer
}

type AppcastResult struct {
	Manifest string `json:"manifest,omitempty"`
	Notes    string `json:"notes,omitempty"`
	Signed   bool   `json:"signed"`
	Entries  int    `json:"entries"`
}

func Appcast(ctx context.Context, opt AppcastOptions) error {
	res := &AppcastResult{}
	err := appcast(ctx, opt, res)
	if opt.JSONOut != nil {
		return EmitJSON(opt.JSONOut, "appcast", res, err)
	}
	return err
}

func appcast(ctx context.Context, opt AppcastOptions, res *AppcastResult) error {
	root, err := filepath.Abs(orDefault(opt.Dir, "."))
	if err != nil {
		return err
	}
	cfg, err := loadProjectConfig(filepath.Join(root, "scorix.yaml"))
	if err != nil {
		return fmt.Errorf("load scorix.yaml: %w", err)
	}
	meta, err := loadAppMetadata(root)
	if err != nil {
		return err
	}
	upd := &UpdateConfig{}
	if cfg.Package != nil && cfg.Package.Update != nil {
		upd = cfg.Package.Update
	}

	artDir := opt.ArtifactsDir
	if artDir == "" {
		artDir = filepath.Join(root, "artifacts")
	}
	baseURLs := opt.BaseURLs
	if len(baseURLs) == 0 && upd.BaseURL != "" {
		baseURLs = []string{upd.BaseURL}
	}
	version := firstNonEmpty(meta.App.Version, "0.0.0")

	files, err := listInstallers(artDir)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return fmt.Errorf("no installer artifacts (.msi/-setup.exe/.dmg/.AppImage/.deb) found in %s - run `scorix package` first", artDir)
	}

	notes, err := releaseNotes(root, upd, version)
	if err != nil {
		return err
	}
	if res.Notes, err = writeReleaseNotes(artDir, notes); err != nil {
		return err
	}
	if res.Notes == "" {
		fmt.Printf("warning: no release notes - package.update.notes is empty and CHANGELOG.md has no section for %s\n", version)
	} else {
		fmt.Printf("==> wrote %s\n", res.Notes)
	}

	priv, err := loadUpdatePrivateKey(upd.SignKeyEnv)
	if err != nil {
		return err
	}
	res.Signed = priv != nil
	var extra []ed25519.PrivateKey
	for _, env := range upd.SignKeyEnvs {
		k, err := loadUpdatePrivateKey(env)
		if err != nil {
			return err
		}
		if k == nil {
			return fmt.Errorf("package.update.sign_key_envs names %s, which is empty: a rotation signed by one key leaves the other side unable to update", env)
		}
		extra = append(extra, k)
	}
	if priv == nil && len(extra) > 0 {
		return fmt.Errorf("package.update.sign_key_envs is set but the main key (sign_key_env) is not")
	}
	if upd.MinimumVersion != "" && !semver.IsValid("v"+strings.TrimPrefix(strings.TrimSpace(upd.MinimumVersion), "v")) {
		return fmt.Errorf("package.update.minimum_version %q is not a version", upd.MinimumVersion)
	}
	if priv == nil {
		fmt.Println("note: no signing key (package.update.sign_key_env unset/empty) - appcast entries will be UNSIGNED")
	}

	var sums []string
	platforms := map[string]platformArtifact{}
	defaultOf := map[string]int{}

	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		base := filepath.Base(f)

		sum := sha256.Sum256(data)
		sums = append(sums, fmt.Sprintf("%s  %s", hex.EncodeToString(sum[:]), base))
		format := installerFormat(base)

		var sigB64 string
		var extraSigs []string
		for _, k := range extra {
			extraSigs = append(extraSigs, base64.StdEncoding.EncodeToString(ed25519.Sign(k, data)))
		}
		if priv != nil {
			sigB64 = base64.StdEncoding.EncodeToString(ed25519.Sign(priv, data))
			if err := os.WriteFile(f+".sig", []byte(sigB64), 0o644); err != nil {
				return err
			}
			fmt.Printf("==> signed %s -> %s.sig\n", base, base)
		}

		keys := platformKeysForArtifact(base)
		if len(keys) == 0 {
			fmt.Printf("warning: could not derive platform key for %s - skipping appcast entry\n", base)
			continue
		}
		for _, k := range keys {
			entry := platformArtifact{
				URLs:             joinAll(baseURLs, base),
				SignatureBase64:  sigB64,
				WithElevatedTask: upd.Elevate && strings.HasPrefix(k, "windows-"),
				Format:           format,
				Signatures:       extraSigs,
			}
			fk := k + "." + format
			if _, dup := platforms[fk]; dup {
				fmt.Printf("warning: two %s artifacts map to platform %q - overwriting with %s (remove stale artifacts so the appcast points at one build)\n", format, k, base)
			}
			platforms[fk] = entry
			rank := defaultRank(k, format)
			if prev, ok := defaultOf[k]; rank >= 0 && (!ok || rank < prev) {
				defaultOf[k] = rank
				platforms[k] = entry
			}
		}
	}

	if upd.Checksums {
		sort.Strings(sums)
		out := filepath.Join(artDir, "SHA256SUMS")
		if err := os.WriteFile(out, []byte(strings.Join(sums, "\n")+"\n"), 0o644); err != nil {
			return err
		}
		fmt.Printf("==> wrote %s\n", out)
	}

	if upd.Appcast {
		ac := staticAppcast{
			Version:   version,
			PubDate:   time.Now().UTC().Format(time.RFC3339),
			Notes:     notes,
			Platforms: platforms,

			MinimumVersion:     upd.MinimumVersion,
			Critical:           upd.Critical,
			PhasedRolloutHours: upd.PhasedRolloutHours,
		}
		data, err := json.MarshalIndent(ac, "", "  ")
		if err != nil {
			return err
		}
		out := filepath.Join(artDir, "appcast.json")
		manifest := append(data, '\n')
		if err := os.WriteFile(out, manifest, 0o644); err != nil {
			return err
		}
		res.Manifest, res.Entries = out, len(platforms)
		fmt.Printf("==> wrote %s (%d platform entries)\n", out, len(platforms))
	}
	return nil
}

// GenerateKeypair prints a fresh Ed25519 keypair (base64).
func GenerateKeypair() error {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	fmt.Println("PUBLIC_KEY_B64 =", base64.StdEncoding.EncodeToString(pub))
	fmt.Println("PRIVATE_KEY_B64 =", base64.StdEncoding.EncodeToString(priv))
	fmt.Println("\nSet the public key in scorix.yaml (modules.updater.public_key_base_64).")
	fmt.Println("Keep the private key secret; expose it to `scorix appcast` via the env named in package.update.sign_key_env.")
	return nil
}

func loadUpdatePrivateKey(env string) (ed25519.PrivateKey, error) {
	v := envVal(env)
	if v == "" {
		return nil, nil
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(v))
	if err != nil {
		return nil, fmt.Errorf("update sign key (env %s) is not valid base64: %w", env, err)
	}
	if len(raw) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("update sign key (env %s) has wrong size %d (want %d) - generate with `scorix keygen`", env, len(raw), ed25519.PrivateKeySize)
	}
	return ed25519.PrivateKey(raw), nil
}

var installerExts = []string{".msi", ".exe", ".dmg", ".appimage", ".deb"}

var defaultFormats = map[string][]string{
	"windows": {"msi", "nsis"},
	"darwin":  {"dmg"},
	"linux":   {"appimage"},
}

func installerFormat(name string) string {
	lower := strings.ToLower(name)
	switch {
	case strings.HasSuffix(lower, ".msi"):
		return "msi"
	case strings.HasSuffix(lower, "-setup.exe"):
		return "nsis"
	case strings.HasSuffix(lower, ".dmg"):
		return "dmg"
	case strings.HasSuffix(lower, ".appimage"):
		return "appimage"
	case strings.HasSuffix(lower, ".deb"):
		return "deb"
	}
	return ""
}

func defaultRank(key, format string) int {
	goos, _, _ := strings.Cut(key, "-")
	return slices.Index(defaultFormats[goos], format)
}

func listInstallers(dir string) ([]string, error) {
	var out []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if ext := strings.ToLower(filepath.Ext(d.Name())); slices.Contains(installerExts, ext) && installerFormat(d.Name()) != "" {
			out = append(out, p)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("scan artifacts dir %s: %w", dir, err)
	}
	sort.Strings(out)
	return out, nil
}

// platformKeysForArtifact maps an artifact filename to the updater's platform
// key(s) ({GOOS}-{GOARCH}). A universal darwin build serves both arches.
func platformKeysForArtifact(name string) []string {
	lower := strings.ToLower(name)
	var goos string
	switch installerFormat(lower) {
	case "msi", "nsis":
		goos = "windows"
	case "dmg":
		goos = "darwin"
	case "appimage", "deb":
		goos = "linux"
	default:
		return nil
	}

	var archs []string
	switch {
	case strings.Contains(lower, "universal"):
		if goos == "darwin" {
			archs = []string{"amd64", "arm64"}
		} else {
			archs = []string{"amd64"}
		}
	case strings.Contains(lower, "arm64"), strings.Contains(lower, "aarch64"):
		archs = []string{"arm64"}
	case strings.Contains(lower, "amd64"), strings.Contains(lower, "x86_64"), strings.Contains(lower, "x64"):
		archs = []string{"amd64"}
	default:
		archs = []string{"amd64"}
	}

	out := make([]string, 0, len(archs))
	for _, a := range archs {
		out = append(out, goos+"-"+a)
	}
	return out
}

func joinAll(bases []string, name string) []string {
	if len(bases) == 0 {
		return []string{name}
	}
	out := make([]string, 0, len(bases))
	for _, b := range bases {
		out = append(out, joinURL(b, name))
	}
	return out
}

func joinURL(base, name string) string {
	if base == "" {
		return name
	}
	return strings.TrimRight(base, "/") + "/" + name
}
