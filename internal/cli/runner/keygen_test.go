package runner

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

const aptManifest = "name: example.com/app\napp:\n  name: Probe\n  version: 1.0.0\npackage:\n  linux:\n    apt:\n      url: https://cdn/app/apt\n      public_key: installer/linux/apt.asc\n"

func needGPG(t *testing.T) {
	t.Helper()
	if !hasTool("gpg") || !hasTool("gpgv") {
		t.Skip("gpg and gpgv are not installed")
	}
}

func aptApp(t *testing.T, manifest string) string {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "scorix.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestKeygenAptMakesAKeyTheReleaseCanSignWith(t *testing.T) {
	needGPG(t)
	root := aptApp(t, aptManifest)
	out := filepath.Join(t.TempDir(), "private.asc")

	res, err := KeygenApt(context.Background(), KeygenAptOptions{Dir: root, Out: out})
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^[0-9A-F]{40}$`).MatchString(res.Fingerprint) {
		t.Errorf("fingerprint %q", res.Fingerprint)
	}
	pub, err := os.ReadFile(filepath.Join(root, "installer", "linux", "apt.asc"))
	if err != nil || !bytes.Contains(pub, []byte("BEGIN PGP PUBLIC KEY BLOCK")) {
		t.Fatalf("public key not written: %v", err)
	}
	fi, err := os.Stat(out)
	// Windows has no POSIX modes: Stat reports 0666 for any writable file.
	if err != nil || (runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600) {
		t.Fatalf("private key %v mode %v", err, fi)
	}
	priv, _ := os.ReadFile(out)

	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "Release"), []byte("Origin: test\n"), 0o644)
	if err := aptSign(context.Background(), dir, string(priv), pub); err != nil {
		t.Fatalf("the release signing step refuses the key: %v", err)
	}
	if vr, _ := validate(t, root); len(only(t, vr, "error")) != 0 {
		t.Errorf("validate still complains: %+v", vr.Findings)
	}
}

func TestKeygenAptNeverReplacesAShippedKeyByAccident(t *testing.T) {
	needGPG(t)
	root := aptApp(t, aptManifest)
	if _, err := KeygenApt(context.Background(), KeygenAptOptions{Dir: root, Stdout: &bytes.Buffer{}}); err != nil {
		t.Fatal(err)
	}
	first, _ := os.ReadFile(filepath.Join(root, "installer", "linux", "apt.asc"))
	if _, err := KeygenApt(context.Background(), KeygenAptOptions{Dir: root, Stdout: &bytes.Buffer{}}); err == nil || !strings.Contains(err.Error(), "--replace") {
		t.Fatalf("a second run = %v, want a refusal naming --replace", err)
	}
	if now, _ := os.ReadFile(filepath.Join(root, "installer", "linux", "apt.asc")); !bytes.Equal(first, now) {
		t.Fatal("the refused run still changed the key")
	}
	if _, err := KeygenApt(context.Background(), KeygenAptOptions{Dir: root, Replace: true, Stdout: &bytes.Buffer{}}); err != nil {
		t.Fatalf("--replace: %v", err)
	}
	if now, _ := os.ReadFile(filepath.Join(root, "installer", "linux", "apt.asc")); bytes.Equal(first, now) {
		t.Fatal("--replace kept the old key")
	}
}

func TestKeygenAptPrintsThePrivateKeyWhenNoOutIsGiven(t *testing.T) {
	needGPG(t)
	var buf bytes.Buffer
	res, err := KeygenApt(context.Background(), KeygenAptOptions{Dir: aptApp(t, aptManifest), Stdout: &buf})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "BEGIN PGP PRIVATE KEY BLOCK") || res.PrivateKey != "stdout" {
		t.Fatalf("printed %q, result %+v", buf.String(), res)
	}
}

func TestKeygenAptKeepsThePrivateKeyOutOfRepositories(t *testing.T) {
	root := aptApp(t, aptManifest)
	if _, err := KeygenApt(context.Background(), KeygenAptOptions{Dir: root, Out: filepath.Join(root, "private.asc")}); err == nil || !strings.Contains(err.Error(), "inside the app") {
		t.Errorf("inside the app = %v", err)
	}
	if !hasTool("git") {
		return
	}
	other := t.TempDir()
	if err := exec.Command("git", "init", "-q", other).Run(); err != nil {
		t.Skip(err)
	}
	if _, err := KeygenApt(context.Background(), KeygenAptOptions{Dir: root, Out: filepath.Join(other, "keys", "private.asc")}); err == nil || !strings.Contains(err.Error(), "git repository") {
		t.Errorf("inside another repository = %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "installer", "linux", "apt.asc")); err == nil {
		t.Error("a refused run still wrote the public key")
	}
}

func TestKeygenAptExplainsTheMissingConfig(t *testing.T) {
	_, err := KeygenApt(context.Background(), KeygenAptOptions{Dir: aptApp(t, "name: example.com/app\n")})
	if !errors.Is(err, errNoAptConfig) {
		t.Fatalf("err = %v", err)
	}
}

func TestKeygenUpdaterTellsHowToRotateInsteadOfReplacing(t *testing.T) {
	root := aptApp(t, "name: example.com/app\npackage:\n  update:\n    sign_key_env: APP_SIGN\nmodules:\n  updater:\n    public_key_base_64: OLDKEY=\n")
	var buf bytes.Buffer
	if err := KeygenUpdater(root, &buf); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"OLDKEY=", "public_keys_base_64", "sign_key_envs", "APP_SIGN"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, buf.String())
		}
	}
}

func TestKeygenAptWritesNoPublicKeyWhenThePrivateKeyCannotBeSaved(t *testing.T) {
	needGPG(t)
	root := aptApp(t, aptManifest)
	out := filepath.Join(t.TempDir(), "missing", "private.asc")
	if _, err := KeygenApt(context.Background(), KeygenAptOptions{Dir: root, Out: out}); err == nil {
		t.Fatal("a private key path that cannot be written still succeeded")
	}
	if _, err := os.Stat(filepath.Join(root, "installer", "linux", "apt.asc")); err == nil {
		t.Fatal("the public key was written while its private half was lost")
	}
}
