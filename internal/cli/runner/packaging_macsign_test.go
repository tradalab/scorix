package runner

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tradalab/scorix/internal/macsig"
)

func boolPtr(b bool) *bool { return &b }

func TestResolveMacSignPicksTheSigningKind(t *testing.T) {
	const devID = "Developer ID Application: Acme (TEAMID1234)"
	const sha1 = "0123456789abcdef0123456789ABCDEF01234567"
	cases := []struct {
		name      string
		cfg       *MacOSSign
		env       string
		skip, frc bool
		kind      macSignKind
		runtime   bool
		notarize  bool
		wantErr   string
	}{
		{name: "no sign block still seals the bundle", kind: macSignAdhoc},
		{name: "not enabled", cfg: &MacOSSign{IdentityEnv: "T_ID"}, env: devID, kind: macSignAdhoc},
		{name: "enabled, no identity, default fallback", cfg: &MacOSSign{Enabled: true, IdentityEnv: "T_ID"}, kind: macSignAdhoc},
		{name: "enabled, no identity, fallback error", cfg: &MacOSSign{Enabled: true, Fallback: "error", IdentityEnv: "T_ID"}, wantErr: "no identity"},
		{name: "--sign without identity", cfg: &MacOSSign{IdentityEnv: "T_ID"}, frc: true, wantErr: "no identity"},
		{name: "developer id by name", cfg: &MacOSSign{Enabled: true, IdentityEnv: "T_ID", Notarize: true}, env: devID, kind: macSignDeveloperID, runtime: true, notarize: true},
		{name: "sha-1 with notarize", cfg: &MacOSSign{Enabled: true, Identity: sha1, Notarize: true}, kind: macSignDeveloperID, runtime: true, notarize: true},
		{name: "sha-1 without notarize", cfg: &MacOSSign{Enabled: true, Identity: sha1}, kind: macSignSelfSigned, runtime: true},
		{name: "self-signed name ignores notarize", cfg: &MacOSSign{Enabled: true, Identity: "Acme Code Signing", Notarize: true}, kind: macSignSelfSigned, runtime: true},
		{name: "explicit self-signed", cfg: &MacOSSign{Mode: "self-signed", Identity: "Acme Code Signing"}, kind: macSignSelfSigned, runtime: true},
		{name: "explicit developer-id without identity", cfg: &MacOSSign{Mode: "developer-id"}, wantErr: "no identity"},
		{name: "explicit adhoc ignores the identity", cfg: &MacOSSign{Mode: "adhoc", Enabled: true, Identity: devID, Notarize: true}, kind: macSignAdhoc},
		{name: "--skip-sign is adhoc, not unsigned", cfg: &MacOSSign{Enabled: true, Identity: devID}, skip: true, kind: macSignAdhoc},
		{name: "off", cfg: &MacOSSign{Mode: "OFF", Enabled: true, Identity: devID}, kind: macSignOff},
		{name: "runtime forced on for adhoc", cfg: &MacOSSign{Mode: "adhoc", HardenedRuntime: boolPtr(true)}, kind: macSignAdhoc, runtime: true},
		{name: "runtime forced off", cfg: &MacOSSign{Enabled: true, Identity: devID, HardenedRuntime: boolPtr(false)}, kind: macSignDeveloperID},
		{name: "unknown mode", cfg: &MacOSSign{Mode: "apple"}, wantErr: "sign.macos.mode"},
		{name: "unknown fallback", cfg: &MacOSSign{Fallback: "skip"}, wantErr: "sign.macos.fallback"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("T_ID", c.env)
			pkg := &PackageConfig{}
			if c.cfg != nil {
				pkg.Sign = &SignConfig{MacOS: c.cfg}
			}
			bc := &BuildContext{pkg: pkg, Root: "/proj", SkipSign: c.skip, ForceSign: c.frc}
			plan, err := bc.resolveMacSign()
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("err = %v, want it to mention %q", err, c.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if plan.Kind != c.kind || plan.Runtime != c.runtime || plan.Notarize != c.notarize {
				t.Fatalf("plan = %s runtime=%v notarize=%v, want %s runtime=%v notarize=%v",
					plan.Kind, plan.Runtime, plan.Notarize, c.kind, c.runtime, c.notarize)
			}
			if plan.Kind == macSignAdhoc && plan.Identity != "" {
				t.Fatalf("adhoc must not carry an identity, got %q", plan.Identity)
			}
		})
	}
}

func TestResolveMacSignMakesEntitlementsAbsolute(t *testing.T) {
	bc := &BuildContext{Root: "/proj", pkg: &PackageConfig{Sign: &SignConfig{MacOS: &MacOSSign{Mode: "adhoc", Entitlements: "installer/mac/app.entitlements"}}}}
	plan, err := bc.resolveMacSign()
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join("/proj", "installer/mac/app.entitlements"); plan.Entitlements != want {
		t.Fatalf("entitlements = %q, want %q", plan.Entitlements, want)
	}
}

func TestCodesignArgsFitEachKind(t *testing.T) {
	cases := []struct {
		plan macSignPlan
		top  bool
		want []string
	}{
		{macSignPlan{Kind: macSignAdhoc}, true,
			[]string{"--force", "--sign", "-", "--timestamp=none", "--identifier", "vn.example.app", "/x/App.app"}},
		{macSignPlan{Kind: macSignAdhoc}, false,
			[]string{"--force", "--sign", "-", "--timestamp=none", "/x/App.app"}},
		{macSignPlan{Kind: macSignSelfSigned, Identity: "Acme", Runtime: true}, true,
			[]string{"--force", "--sign", "Acme", "--options", "runtime", "--timestamp=none", "--identifier", "vn.example.app", "/x/App.app"}},
		{macSignPlan{Kind: macSignDeveloperID, Identity: "Developer ID Application: A (T)", Runtime: true, Entitlements: "/e.plist"}, true,
			[]string{"--force", "--sign", "Developer ID Application: A (T)", "--options", "runtime", "--timestamp", "--identifier", "vn.example.app", "--entitlements", "/e.plist", "/x/App.app"}},
		{macSignPlan{Kind: macSignDeveloperID, Identity: "D", Runtime: true, Entitlements: "/e.plist"}, false,
			[]string{"--force", "--sign", "D", "--options", "runtime", "--timestamp", "/x/App.app"}},
	}
	for _, c := range cases {
		if got := codesignArgs(c.plan, "/x/App.app", c.top, "vn.example.app"); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s top=%v:\n got %q\nwant %q", c.plan.Kind, c.top, got, c.want)
		}
	}
}

func writeMachO(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	hdr := make([]byte, 32)
	binary.BigEndian.PutUint32(hdr, 0xcffaedfe) // 64-bit little-endian Mach-O, as read big-endian
	if err := os.WriteFile(path, hdr, 0o755); err != nil {
		t.Fatal(err)
	}
}

// fakeBundle lays out an app with nested code in the places codesign cares about.
func fakeBundle(t *testing.T) string {
	t.Helper()
	app := filepath.Join(t.TempDir(), "App.app")
	c := filepath.Join(app, "Contents")
	writeMachO(t, filepath.Join(c, "MacOS", "App"))
	writeMachO(t, filepath.Join(c, "MacOS", "helper"))
	writeMachO(t, filepath.Join(c, "Frameworks", "libx.dylib"))
	writeMachO(t, filepath.Join(c, "Frameworks", "X.framework", "Versions", "A", "X"))
	if err := os.Symlink("Versions/A/X", filepath.Join(c, "Frameworks", "X.framework", "X")); err != nil {
		t.Fatal(err)
	}
	writeMachO(t, filepath.Join(c, "Helpers", "Agent.app", "Contents", "MacOS", "Agent"))
	if err := os.MkdirAll(filepath.Join(c, "Resources"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{
		"Resources/AppIcon.icns": "icns",
		"Resources/app.js":       "console.log(1)",
		"Info.plist":             "<plist><dict><key>CFBundleExecutable</key>\n  <string>App</string></dict></plist>",
	} {
		if err := os.WriteFile(filepath.Join(c, name), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return app
}

func TestNestedCodeIsSignedInsideOut(t *testing.T) {
	app := fakeBundle(t)
	got, err := nestedCode(app)
	if err != nil {
		t.Fatal(err)
	}
	c := filepath.Join(app, "Contents")
	rel := make([]string, len(got))
	for i, p := range got {
		rel[i], _ = filepath.Rel(c, p)
	}
	want := []string{
		"Frameworks/X.framework/Versions/A/X",
		"Helpers/Agent.app/Contents/MacOS/Agent",
		"Frameworks/X.framework",
		"Frameworks/libx.dylib",
		"Helpers/Agent.app",
		"MacOS/helper",
	}
	for i := range want {
		want[i] = filepath.FromSlash(want[i])
	}
	if !reflect.DeepEqual(rel, want) {
		t.Fatalf("nestedCode =\n %q\nwant\n %q", rel, want)
	}
}

func TestIsMachOTellsAFatBinaryFromAJavaClass(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, words ...uint32) string {
		b := make([]byte, 4*len(words))
		for i, w := range words {
			binary.BigEndian.PutUint32(b[4*i:], w)
		}
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	cases := map[string]bool{
		write("fat", 0xcafebabe, 2):       true,
		write("class", 0xcafebabe, 0x41):  false, // minor 0, major 65
		write("thin", 0xcffaedfe, 0):      true,
		write("text", 0x23212f62, 0x696e): false, // "#!/bin"
		write("short", 0xcffaedfe):        false,
	}
	for p, want := range cases {
		if got := isMachO(p); got != want {
			t.Errorf("isMachO(%s) = %v, want %v", filepath.Base(p), got, want)
		}
	}
}

// fakeCodesign records the codesign calls and answers -d like the real tool.
type fakeCodesign struct {
	calls    [][]string
	describe string
	verify   error
}

func (f *fakeCodesign) install(t *testing.T) {
	t.Helper()
	oldRun, oldHave := macsig.Run, haveCodesign
	t.Cleanup(func() { macsig.Run, haveCodesign = oldRun, oldHave })
	haveCodesign = func() bool { return true }
	macsig.Run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		f.calls = append(f.calls, append([]string{name}, args...))
		switch {
		case len(args) > 0 && args[0] == "--verify":
			return nil, f.verify
		case len(args) > 0 && args[0] == "-d":
			return []byte(f.describe), nil
		}
		return nil, nil
	}
}

func TestSignMacBundleSignsNestedCodeThenTheBundle(t *testing.T) {
	app := fakeBundle(t)
	f := &fakeCodesign{}
	f.install(t)
	bc := &BuildContext{Identifier: "vn.example.app"}
	if err := signMacBundle(context.Background(), bc, macSignPlan{Kind: macSignAdhoc}, app); err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != 7 {
		t.Fatalf("want 6 nested signs and the bundle, got %d: %q", len(f.calls), f.calls)
	}
	last := f.calls[len(f.calls)-1]
	if last[len(last)-1] != app || !strings.Contains(strings.Join(last, " "), "--identifier vn.example.app") {
		t.Fatalf("the bundle must be signed last with its identifier, got %q", last)
	}
	for _, c := range f.calls {
		if c[0] != "codesign" || strings.Contains(strings.Join(c, " "), "--deep") {
			t.Fatalf("signing must not use --deep: %q", c)
		}
	}
}

func TestSignMacBundleOffMacOS(t *testing.T) {
	old := haveCodesign
	t.Cleanup(func() { haveCodesign = old })
	haveCodesign = func() bool { return false }
	t.Setenv("PATH", t.TempDir()) // no rcodesign either
	ctx := context.Background()
	if err := signMacBundle(ctx, &BuildContext{}, macSignPlan{Kind: macSignAdhoc}, "/x/App.app"); err != nil {
		t.Fatalf("adhoc without tools warns, got %v", err)
	}
	if err := signMacBundle(ctx, &BuildContext{}, macSignPlan{Kind: macSignAdhoc, Strict: true}, "/x/App.app"); err == nil {
		t.Fatal("adhoc without tools must fail when strict")
	}
	if err := signMacBundle(ctx, &BuildContext{}, macSignPlan{Kind: macSignSelfSigned, Identity: "A"}, "/x/App.app"); err == nil {
		t.Fatal("a certificate needs codesign")
	}
}

func TestVerifyMacBundleRejectsWhatWasNotAsked(t *testing.T) {
	const adhoc = "Identifier=vn.example.app\nCodeDirectory v=20400 size=1 flags=0x2(adhoc) hashes=1+1\nSignature=adhoc\nTeamIdentifier=not set\n"
	const linker = "Identifier=a.out\nCodeDirectory v=20400 size=1 flags=0x20002(adhoc,linker-signed) hashes=1+0\nSignature=adhoc\nInfo.plist=not bound\nSealed Resources=none\n"
	const devID = "Identifier=vn.example.app\nAuthority=Developer ID Application: A (T)\nAuthority=Apple Root CA\nTeamIdentifier=T\n"
	const self = "Identifier=vn.example.app\nAuthority=Acme Code Signing\nTeamIdentifier=not set\n"
	cases := []struct {
		name, describe string
		kind           macSignKind
		verify         error
		ok             bool
	}{
		{"adhoc as asked", adhoc, macSignAdhoc, nil, true},
		{"strict verify fails", adhoc, macSignAdhoc, os.ErrInvalid, false},
		{"still the linker's", linker, macSignAdhoc, nil, false},
		{"developer id as asked", devID, macSignDeveloperID, nil, true},
		{"adhoc when developer id was asked", adhoc, macSignDeveloperID, nil, false},
		{"self-signed as asked", self, macSignSelfSigned, nil, true},
		{"self-signed when developer id was asked", self, macSignDeveloperID, nil, false},
		{"wrong identifier", strings.Replace(adhoc, "vn.example.app", "a.out", 1), macSignAdhoc, nil, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := &fakeCodesign{describe: c.describe, verify: c.verify}
			f.install(t)
			err := verifyMacBundle(context.Background(), &BuildContext{Identifier: "vn.example.app"}, macSignPlan{Kind: c.kind}, "/x/App.app")
			if (err == nil) != c.ok {
				t.Fatalf("err = %v, want ok=%v", err, c.ok)
			}
		})
	}
}

func TestSignMacFileOnlySignsTheDMGWithADeveloperID(t *testing.T) {
	f := &fakeCodesign{}
	f.install(t)
	ctx := context.Background()
	for _, k := range []macSignKind{macSignOff, macSignAdhoc, macSignSelfSigned} {
		if err := signMacFile(ctx, macSignPlan{Kind: k, Identity: "A"}, "/x/a.dmg"); err != nil {
			t.Fatal(err)
		}
	}
	if len(f.calls) != 0 {
		t.Fatalf("only a Developer ID signs the dmg, got %q", f.calls)
	}
	if err := signMacFile(ctx, macSignPlan{Kind: macSignDeveloperID, Identity: "D"}, "/x/a.dmg"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"codesign", "--force", "--sign", "D", "--timestamp", "/x/a.dmg"}; len(f.calls) != 1 || !reflect.DeepEqual(f.calls[0], want) {
		t.Fatalf("calls = %q, want %q", f.calls, want)
	}
}
