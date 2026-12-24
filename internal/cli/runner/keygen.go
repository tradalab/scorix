package runner

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// KeygenAptOptions drives `scorix keygen apt`.
type KeygenAptOptions struct {
	Dir     string
	Out     string
	Replace bool
	Stdout  io.Writer
}

// KeygenAptResult reports what `scorix keygen apt` wrote.
type KeygenAptResult struct {
	PublicKey   string `json:"public_key"`
	PrivateKey  string `json:"private_key"`
	Fingerprint string `json:"fingerprint"`
}

var errNoAptConfig = errors.New(`scorix.yaml has no package.linux.apt block; add one first:

package:
  linux:
    apt:
      url: https://<cdn>/<app-prefix>/apt
      public_key: installer/linux/apt.asc`)

// KeygenApt creates the app's apt signing key: public half to package.linux.apt.public_key,
// private half to Out (0600, refused inside a repository) or Stdout. An existing public key is
// refused unless Replace, since installed .deb copies trust only it.
func KeygenApt(ctx context.Context, opt KeygenAptOptions) (*KeygenAptResult, error) {
	if opt.Stdout == nil {
		opt.Stdout = os.Stdout
	}
	root, err := filepath.Abs(orDefault(opt.Dir, "."))
	if err != nil {
		return nil, err
	}
	cfg, err := loadProjectConfig(filepath.Join(root, "scorix.yaml"))
	if err != nil {
		return nil, fmt.Errorf("load scorix.yaml: %w", err)
	}
	c := cfg.Package.apt()
	if c == nil || strings.TrimSpace(c.PublicKey) == "" {
		return nil, errNoAptConfig
	}
	pubPath := c.PublicKey
	if !filepath.IsAbs(pubPath) {
		pubPath = filepath.Join(root, pubPath)
	}
	if fileExists(pubPath) && !opt.Replace {
		return nil, fmt.Errorf("%s already exists. Every installed .deb trusts only that key, so a new one stops them updating for good; pass --replace only if no copy was ever shipped", c.PublicKey)
	}
	var outPath string
	if opt.Out != "" {
		if outPath, err = filepath.Abs(opt.Out); err != nil {
			return nil, err
		}
		if err := refuseInsideRepo(root, outPath); err != nil {
			return nil, err
		}
		if fileExists(outPath) {
			return nil, fmt.Errorf("%s already exists; pick another --out", outPath)
		}
	}
	if !hasTool("gpg") || !hasTool("gpgv") {
		return nil, errors.New("keygen apt: gpg and gpgv are needed")
	}

	name := cfg.Name
	if meta, err := loadAppMetadata(root); err == nil && meta.App.Name != "" {
		name = meta.App.Name
	}
	pub, priv, fpr, err := gpgSigningKey(ctx, name+" apt (scorix)")
	if err != nil {
		return nil, err
	}
	if err := aptSelfTest(ctx, priv, pub); err != nil {
		return nil, err
	}

	res := &KeygenAptResult{PublicKey: pubPath, PrivateKey: "stdout", Fingerprint: fpr}
	if outPath != "" {
		if err := writeNewFile(outPath, priv, 0o600); err != nil {
			return nil, fmt.Errorf("write the private key, nothing else was written: %w", err)
		}
		res.PrivateKey = outPath
	}
	if err := os.MkdirAll(filepath.Dir(pubPath), 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(pubPath, pub, 0o644); err != nil {
		return nil, err
	}
	if outPath == "" {
		fmt.Fprint(opt.Stdout, string(priv))
	}
	return res, nil
}

// PrintKeygenAptNextSteps says what the CLI cannot do for the user.
func PrintKeygenAptNextSteps(w io.Writer, res *KeygenAptResult) {
	fmt.Fprintf(w, `==> wrote the public key %s (commit it)
==> fingerprint %s

The private key %s
  1. add it as the GitHub Actions secret %s of the repository that runs the release,
     the whole block including the BEGIN and END lines
  2. keep a copy in the team's password manager, with the fingerprint
  3. then delete the file (shred -u on Linux)
Losing it, or making a new one, leaves every installed .deb on the version it has.
`, res.PublicKey, res.Fingerprint, privateKeyWhere(res.PrivateKey), aptKeyEnv)
}

func writeNewFile(path string, data []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(path)
		return err
	}
	return f.Close()
}

func privateKeyWhere(p string) string {
	if p == "stdout" {
		return "was printed above:"
	}
	return "is in " + p + ":"
}

func refuseInsideRepo(root, out string) error {
	if rel, err := filepath.Rel(root, out); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("--out %s is inside the app, where a commit can pick it up; write the private key outside it", out)
	}
	if !hasTool("git") {
		return nil
	}
	dir := filepath.Dir(out)
	for !fileExists(dir) && filepath.Dir(dir) != dir {
		dir = filepath.Dir(dir)
	}
	if top, err := exec.Command("git", "-C", dir, "rev-parse", "--show-toplevel").Output(); err == nil {
		return fmt.Errorf("--out %s is inside the git repository %s; write the private key outside any repository", out, strings.TrimSpace(string(top)))
	}
	return nil
}

func gpgSigningKey(ctx context.Context, uid string) (pub, priv []byte, fingerprint string, err error) {
	home, err := os.MkdirTemp("", "scorix-keygen-gpg-*")
	if err != nil {
		return nil, nil, "", err
	}
	defer os.RemoveAll(home)
	defer func() {
		if hasTool("gpgconf") {
			_ = exec.Command("gpgconf", "--homedir", gpgPath(home), "--kill", "all").Run()
		}
	}()
	if err := os.Chmod(home, 0o700); err != nil {
		return nil, nil, "", err
	}
	gpg := func(args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, "gpg", append([]string{"--homedir", gpgPath(home), "--batch", "--yes", "--pinentry-mode", "loopback", "--passphrase", ""}, args...)...)
		var out, errb bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errb
		if err := cmd.Run(); err != nil {
			return nil, fmt.Errorf("gpg %s: %w: %s", args[0], err, strings.TrimSpace(errb.String()))
		}
		return out.Bytes(), nil
	}
	if _, err := gpg("--quick-gen-key", uid, "ed25519", "sign", "never"); err != nil {
		return nil, nil, "", err
	}
	list, err := gpg("--with-colons", "--list-keys")
	if err != nil {
		return nil, nil, "", err
	}
	for line := range strings.SplitSeq(string(list), "\n") {
		if f := strings.Split(line, ":"); len(f) > 9 && f[0] == "fpr" {
			fingerprint = f[9]
			break
		}
	}
	if fingerprint == "" {
		return nil, nil, "", errors.New("keygen apt: gpg made a key but listed no fingerprint")
	}
	if pub, err = gpg("--armor", "--export", fingerprint); err != nil {
		return nil, nil, "", err
	}
	if priv, err = gpg("--armor", "--export-secret-keys", fingerprint); err != nil {
		return nil, nil, "", err
	}
	return pub, priv, fingerprint, nil
}

func aptSelfTest(ctx context.Context, priv, pub []byte) error {
	dir, err := os.MkdirTemp("", "scorix-keygen-check-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if err := os.WriteFile(filepath.Join(dir, "Release"), []byte("Origin: scorix keygen self-test\n"), 0o644); err != nil {
		return err
	}
	if err := aptSign(ctx, dir, string(priv), pub); err != nil {
		return fmt.Errorf("keygen apt: the new key failed the signing check the release runs: %w", err)
	}
	return nil
}

// KeygenUpdater prints a fresh Ed25519 keypair for the updater and warns when the app in dir
// already has one, since replacing it strands every installed copy.
func KeygenUpdater(dir string, w io.Writer) error {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	root, _ := filepath.Abs(orDefault(dir, "."))
	signEnv, current := "SCORIX_UPDATE_PRIVATE_KEY", ""
	if cfg, err := loadProjectConfig(filepath.Join(root, "scorix.yaml")); err == nil {
		if cfg.Package != nil && cfg.Package.Update != nil && cfg.Package.Update.SignKeyEnv != "" {
			signEnv = cfg.Package.Update.SignKeyEnv
		}
		if u, ok := cfg.Modules["updater"].(map[string]any); ok {
			current, _ = u["public_key_base_64"].(string)
		}
	}
	fmt.Fprintln(w, "PUBLIC_KEY_B64 =", base64.StdEncoding.EncodeToString(pub))
	fmt.Fprintln(w, "PRIVATE_KEY_B64 =", base64.StdEncoding.EncodeToString(priv))
	fmt.Fprintln(w)
	if strings.TrimSpace(current) != "" {
		fmt.Fprintf(w, `This app already trusts %s.
Replacing modules.updater.public_key_base_64 stops every installed copy from updating. To rotate:
  1. add the new public key to modules.updater.public_keys_base_64
  2. sign with both: keep %s, and name the new private key in package.update.sign_key_envs
  3. move public_key_base_64 to the new key only once no copy older than step 1 is in use
`, current, signEnv)
		return nil
	}
	fmt.Fprintln(w, "Set the public key in scorix.yaml (modules.updater.public_key_base_64).")
	fmt.Fprintf(w, "Keep the private key secret; expose it to `scorix appcast` as the env %s (package.update.sign_key_env).\n", signEnv)
	return nil
}
