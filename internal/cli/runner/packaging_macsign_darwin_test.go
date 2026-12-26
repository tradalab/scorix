//go:build darwin

package runner

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tradalab/scorix/internal/macsig"
)

const helloPlist = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>CFBundleExecutable</key>
  <string>Hello</string>
  <key>CFBundleIdentifier</key>
  <string>com.example.hello</string>
  <key>CFBundleName</key>
  <string>Hello</string>
  <key>CFBundlePackageType</key>
  <string>APPL</string>
  <key>CFBundleShortVersionString</key>
  <string>1.0.0</string>
  <key>CFBundleVersion</key>
  <string>1.0.0</string>
</dict>
</plist>
`

// helloApp builds a real bundle the way the packager does: a Go executable
// (carrying the linker's signature on arm64), a helper, Info.plist, Resources.
func helloApp(t *testing.T) string {
	t.Helper()
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	app := filepath.Join(t.TempDir(), "Hello.app")
	exe := filepath.Join(app, "Contents", "MacOS", "Hello")
	if err := os.MkdirAll(filepath.Dir(exe), 0o755); err != nil {
		t.Fatal(err)
	}
	build := exec.Command("go", "build", "-o", exe, "main.go")
	build.Dir = src
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOFLAGS=")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	helper := filepath.Join(app, "Contents", "Helpers", "hello-helper")
	if err := os.MkdirAll(filepath.Dir(helper), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := copyFile(exe, helper); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(helper, 0o755)
	if err := os.MkdirAll(filepath.Join(app, "Contents", "Resources"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(app, "Contents", "Resources", "app.js"), []byte("console.log(1)\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(app, "Contents", "Info.plist"), []byte(helloPlist), 0o644); err != nil {
		t.Fatal(err)
	}
	return app
}

// The bug this all exists for: a bundle around a linker-signed executable
// fails the check Gatekeeper makes, and ad-hoc signing the bundle fixes it.
func TestAdhocSigningSealsWhatTheLinkerLeftOpen(t *testing.T) {
	ctx := context.Background()
	app := helloApp(t)
	if err := macsig.Verify(ctx, app); err == nil {
		t.Fatal("a bundle with only the linker's signature passed codesign --verify --strict; the premise changed")
	}

	bc := &BuildContext{Identifier: "com.example.hello"}
	plan := macSignPlan{Kind: macSignAdhoc}
	if err := signMacBundle(ctx, bc, plan, app); err != nil {
		t.Fatal(err)
	}
	if err := verifyMacBundle(ctx, bc, plan, app); err != nil {
		t.Fatal(err)
	}
	info, err := macsig.Describe(ctx, filepath.Join(app, "Contents", "Helpers", "hello-helper"))
	if err != nil || info.LinkerSigned || info.Kind != macsig.Adhoc {
		t.Fatalf("the helper was not re-signed: %+v %v", info, err)
	}
}

const alarmThenExec = `alarm 30; exec @ARGV or die "exec: $!"`

func orAlarm(name string, args ...string) *exec.Cmd {
	return exec.Command("perl", append([]string{"-e", alarmThenExec, name}, args...)...)
}

// keychainIdentity imports a fresh self-signed certificate into a throwaway
// keychain, trusts it for code signing, and puts the keychain on the search
// list for the test. It touches the user's keychain list and the admin trust
// store, so it runs only where SCORIX_TEST_KEYCHAIN=1 says that is fine (CI).
func keychainIdentity(t *testing.T) string {
	t.Helper()
	if os.Getenv("SCORIX_TEST_KEYCHAIN") != "1" {
		t.Skip("set SCORIX_TEST_KEYCHAIN=1 to import a test certificate into a temporary keychain")
	}
	ctx := context.Background()
	const name = "Scorix Test Code Signing"
	p12 := filepath.Join(t.TempDir(), "test.p12")
	var out bytes.Buffer
	if _, err := KeygenMacOSCert(ctx, KeygenMacOSCertOptions{Dir: t.TempDir(), Name: name, Years: 1, Out: p12, Stdout: &out}); err != nil {
		t.Fatal(err)
	}
	_, p12pw, _ := strings.Cut(strings.TrimSpace(out.String()), "MACOS_CERT_PW=")

	run := func(name string, args ...string) string {
		t.Helper()
		b, err := orAlarm(name, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, b)
		}
		return string(b)
	}
	kc := filepath.Join(t.TempDir(), "scorix-test.keychain-db")
	const kcpw = "scorix-test"
	run("security", "create-keychain", "-p", kcpw, kc)
	t.Cleanup(func() { _ = orAlarm("security", "delete-keychain", kc).Run() })
	run("security", "set-keychain-settings", "-lut", "3600", kc)
	run("security", "unlock-keychain", "-p", kcpw, kc)
	run("security", "import", p12, "-k", kc, "-P", p12pw, "-T", "/usr/bin/codesign")
	run("security", "set-key-partition-list", "-S", "apple-tool:,apple:,codesign:", "-s", "-k", kcpw, kc)

	var list []string
	for _, l := range strings.Split(run("security", "list-keychains", "-d", "user"), "\n") {
		if l = strings.Trim(strings.TrimSpace(l), `"`); l != "" {
			list = append(list, l)
		}
	}
	run("security", append([]string{"list-keychains", "-d", "user", "-s", kc}, list...)...)
	t.Cleanup(func() {
		_ = orAlarm("security", append([]string{"list-keychains", "-d", "user", "-s"}, list...)...).Run()
	})

	cert := filepath.Join(t.TempDir(), "cert.pem")
	extract := exec.Command("openssl", "pkcs12", "-in", p12, "-nokeys", "-clcerts", "-out", cert, "-passin", "env:PW")
	extract.Env = append(os.Environ(), "PW="+p12pw)
	if b, err := extract.CombinedOutput(); err != nil {
		t.Fatalf("extract cert: %v\n%s", err, b)
	}
	run("sudo", "-n", "perl", "-e", alarmThenExec, "security", "add-trusted-cert", "-d", "-r", "trustRoot", "-p", "codeSign", "-k", "/Library/Keychains/System.keychain", cert)
	t.Cleanup(func() {
		untrust := exec.Command("sudo", "-n", "perl", "-e", alarmThenExec, "security", "remove-trusted-cert", "-d", cert)
		if b, err := untrust.CombinedOutput(); err != nil {
			t.Logf("%q may still be trusted on this machine, remove-trusted-cert did not finish: %v\n%s", name, err, b)
		}
	})
	return name
}

// A self-signed identity gives every build the same designated requirement:
// the next build satisfies it, an ad-hoc one does not, and the updater's
// decision follows.
func TestSelfSignedBuildsShareARequirement(t *testing.T) {
	identity := keychainIdentity(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	bc := &BuildContext{Identifier: "com.example.hello"}
	self := macSignPlan{Kind: macSignSelfSigned, Identity: identity, Runtime: true}

	first, second, adhoc := helloApp(t), helloApp(t), helloApp(t)
	for _, app := range []string{first, second} {
		if err := signMacBundle(ctx, bc, self, app); err != nil {
			t.Fatal(err)
		}
		if err := verifyMacBundle(ctx, bc, self, app); err != nil {
			t.Fatal(err)
		}
	}
	if err := signMacBundle(ctx, bc, macSignPlan{Kind: macSignAdhoc}, adhoc); err != nil {
		t.Fatal(err)
	}

	req, err := macsig.Requirement(ctx, first)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(req, "com.example.hello") || !strings.Contains(req, "certificate") {
		t.Fatalf("designated requirement %q does not pin the identifier and certificate", req)
	}
	if err := macsig.Satisfies(ctx, second, req); err != nil {
		t.Fatalf("a second build with the same certificate must satisfy the first's requirement: %v", err)
	}
	if err := macsig.Satisfies(ctx, adhoc, req); err == nil {
		t.Fatal("an ad-hoc build satisfied a certificate's requirement")
	}
}
