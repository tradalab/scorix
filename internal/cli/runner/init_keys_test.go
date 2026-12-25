package runner

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/tradalab/scorix/config"
)

func scaffoldWithIdentity(t *testing.T, opt InitOptions) (root string, res *InitResult) {
	t.Helper()
	root = t.TempDir()
	res = &InitResult{}
	data := projectTemplateData(opt.Name, "vanilla-ts")
	if err := addInitIdentity(context.Background(), opt, root, data, res); err != nil {
		t.Fatal(err)
	}
	if err := writeTemplateFS("static/project", root, data); err != nil {
		t.Fatal(err)
	}
	if err := res.Keys.writeAptPublic(root); err != nil {
		t.Fatal(err)
	}
	return root, res
}

func updaterPublicKey(t *testing.T, root string) string {
	t.Helper()
	cfg, err := loadProjectConfig(filepath.Join(root, "scorix.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	u, _ := cfg.Modules["updater"].(map[string]any)
	key, _ := u["public_key_base_64"].(string)
	if on, _ := u["enabled"].(bool); on {
		t.Error("the updater is on in a new app that has no endpoint")
	}
	return key
}

func TestANewAppTrustsTheUpdaterKeyWhosePrivateHalfInitSaved(t *testing.T) {
	root, res := scaffoldWithIdentity(t, InitOptions{Name: "hello", KeysDir: t.TempDir()})
	t.Setenv("INIT_TEST_KEY", readKey(t, res.Keys, updateKeyEnv))
	priv, err := loadUpdatePrivateKey("INIT_TEST_KEY")
	if err != nil {
		t.Fatal(err)
	}
	if got := base64.StdEncoding.EncodeToString(priv.Public().(ed25519.PublicKey)); got != updaterPublicKey(t, root) {
		t.Fatalf("scorix.yaml trusts %q, the saved key signs as %q", updaterPublicKey(t, root), got)
	}
	cfg, err := loadProjectConfig(filepath.Join(root, "scorix.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Package.Update.SignKeyEnv != updateKeyEnv || cfg.Package.Windows.UpgradeCode != res.UpgradeCode || uuid.Validate(res.UpgradeCode) != nil {
		t.Fatalf("package = %+v %+v, want upgrade code %q", cfg.Package.Update, cfg.Package.Windows, res.UpgradeCode)
	}
}

func TestTwoAppsOfOneNameShareNoIdentity(t *testing.T) {
	keys := t.TempDir()
	rootA, a := scaffoldWithIdentity(t, InitOptions{Name: "hello", KeysDir: keys})
	rootB, b := scaffoldWithIdentity(t, InitOptions{Name: "hello", KeysDir: keys})
	if a.UpgradeCode == b.UpgradeCode || a.Keys.Dir == b.Keys.Dir || updaterPublicKey(t, rootA) == updaterPublicKey(t, rootB) {
		t.Fatalf("shared identity: %+v and %+v", a, b)
	}
}

func TestInitLeavesNoPrivateKeyInTheProjectOrItsOutput(t *testing.T) {
	root, res := scaffoldWithIdentity(t, InitOptions{Name: "hello", KeysDir: t.TempDir()})
	var out bytes.Buffer
	res.Keys.print(&out)
	if err := EmitJSON(&out, "init", res, nil); err != nil {
		t.Fatal(err)
	}
	places := map[string]string{"the output": out.String()}
	if err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(p)
		places[p] = string(data)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for _, secret := range res.Keys.Secrets {
		if secret == macIdentityEnv {
			continue
		}
		value := readKey(t, res.Keys, secret)
		for where, text := range places {
			if strings.Contains(text, value) {
				t.Errorf("%s holds the value of %s", where, secret)
			}
		}
		if runtime.GOOS == "windows" {
			continue
		}
		if st, err := os.Stat(filepath.Join(res.Keys.Dir, secret)); err != nil || st.Mode().Perm() != 0o600 {
			t.Errorf("%s: mode %v, %v", secret, st.Mode(), err)
		}
	}
}

func TestTheAptBlockOfANewAppNamesTheKeyThatSigns(t *testing.T) {
	if !hasTool("gpg") || !hasTool("gpgv") {
		t.Skip("needs gpg and gpgv")
	}
	root, res := scaffoldWithIdentity(t, InitOptions{Name: "hello", KeysDir: t.TempDir()})
	pub, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(aptPublicKeyPath)))
	if err != nil {
		t.Fatal(err)
	}
	if err := aptSelfTest(context.Background(), []byte(readKey(t, res.Keys, aptKeyEnv)), pub); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "scorix.yaml")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(raw), "\n")
	at := slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(l, "  # linux:") })
	if at < 0 {
		t.Fatal("the commented package.linux block is gone")
	}
	for i := at; i < at+4; i++ {
		lines[i] = strings.Replace(lines[i], "  # ", "  ", 1)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadProjectConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if c := cfg.Package.apt(); c == nil || c.PublicKey != aptPublicKeyPath || c.URL == "" {
		t.Fatalf("uncommented, package.linux.apt = %+v", c)
	}
}

func TestInitWithoutKeysStillGivesTheAppItsOwnUpgradeCode(t *testing.T) {
	root, res := scaffoldWithIdentity(t, InitOptions{Name: "hello", NoKeys: true})
	if res.Keys != nil || updaterPublicKey(t, root) != "" || res.UpgradeCode == "" {
		t.Fatalf("result = %+v", res)
	}
	raw, err := os.ReadFile(filepath.Join(root, "scorix.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := config.FromBytes(raw); err != nil {
		t.Fatal(err)
	}
}

func TestInitRefusesToKeepPrivateKeysWhereACommitCanTakeThem(t *testing.T) {
	repo := t.TempDir()
	if err := exec.Command("git", "init", "-q", repo).Run(); err != nil {
		t.Skip("needs git")
	}
	root := t.TempDir()
	for name, dir := range map[string]string{"another repository": repo, "the app": filepath.Join(root, "keys")} {
		err := addInitIdentity(context.Background(), InitOptions{Name: "hello", KeysDir: dir}, root, map[string]string{}, &InitResult{})
		if err == nil || !strings.Contains(err.Error(), "--keys-dir") || strings.Contains(err.Error(), "--out") {
			t.Errorf("keys in %s: %v", name, err)
		}
	}
}

func TestTheReleaseWorkflowReadsTheCommentedBlocksOfANewApp(t *testing.T) {
	workflow, err := os.ReadFile(filepath.FromSlash("../../../.github/workflows/scorix-release.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !hasTool("gpg") || !hasTool("gpgv") {
		t.Skip("the apt block needs gpg and gpgv")
	}
	root, _ := scaffoldWithIdentity(t, InitOptions{Name: "hello", KeysDir: t.TempDir()})
	raw, err := os.ReadFile(filepath.Join(root, "scorix.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	manifest := regexp.MustCompile(`(?m)^( +)# (targets:|  - \{|linux:|  apt:|    url:|    public_key:|provider:)`).ReplaceAllString(string(raw), "$1$2")
	for _, pattern := range []string{
		`^  targets:\n((?:    -.*\n)+)`,
		`^    provider:\s*(\w+)`,
		`^  linux:\n(?:    .*\n)*?    apt:`,
	} {
		if !strings.Contains(string(workflow), `r"`+pattern+`"`) {
			t.Errorf("scorix-release.yml no longer reads the manifest with %s", pattern)
		}
		if !regexp.MustCompile("(?m)" + pattern).MatchString(manifest) {
			t.Errorf("uncommented, the manifest does not match %s:\n%s", pattern, manifest)
		}
	}
	path := filepath.Join(root, "scorix.yaml")
	if err := os.WriteFile(path, []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadProjectConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Package.Targets) != 3 {
		t.Fatalf("targets = %+v", cfg.Package.Targets)
	}
}

func TestInitKeepsTheAptKeyADirectoryAlreadyHas(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, filepath.FromSlash(aptPublicKeyPath))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("shipped"), 0o644); err != nil {
		t.Fatal(err)
	}
	res := &InitResult{}
	if err := addInitIdentity(context.Background(), InitOptions{Name: "hello", KeysDir: t.TempDir()}, root, map[string]string{}, res); err != nil {
		t.Fatal(err)
	}
	if err := res.Keys.writeAptPublic(root); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "shipped" {
		t.Fatalf("apt.asc = %q, %v", got, err)
	}
	if slices.Contains(res.Keys.Secrets, aptKeyEnv) || !strings.Contains(strings.Join(res.Keys.Skipped, " "), "already") {
		t.Fatalf("keys = %+v, want the apt key skipped", res.Keys)
	}
}

func TestInitMakesNoCertificateThatPassesForApples(t *testing.T) {
	if _, _, err := newMacCert(context.Background(), "Apple Code Signing"); err == nil || !strings.Contains(err.Error(), "Apple") {
		t.Fatalf("err = %v", err)
	}
}

func TestInitRefusesABadNameBeforeItWritesAnything(t *testing.T) {
	root, keys := t.TempDir(), t.TempDir()
	err := initProject(context.Background(), InitOptions{Name: "my app", Dir: root, Shell: "vanilla-ts", KeysDir: keys}, &InitResult{})
	if err == nil || !strings.Contains(err.Error(), "my app") {
		t.Fatalf("err = %v", err)
	}
	for _, dir := range []string{root, keys} {
		if left, _ := os.ReadDir(dir); len(left) != 0 {
			t.Errorf("%s holds %v", dir, left)
		}
	}
}

func readKey(t *testing.T, k *InitKeys, secret string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(k.Dir, secret))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
