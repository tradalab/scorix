package runner

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/tradalab/scorix/internal/macsig"
)

// macSignKind is how a macOS bundle gets signed.
//
// No bundle leaves scorix with only the Go linker's signature. That signature
// covers the executable but not Info.plist or Resources, so Gatekeeper reports a
// downloaded copy as broken and offers no way to open it - Tendon shipped that
// way from 0.3.13 to 0.4.16. An ad-hoc signature over the whole bundle is the
// floor: Gatekeeper still asks before the first launch, but "Open Anyway" in
// System Settings works, the way Tauri ("-") and electron-builder treat a build
// with no certificate.
type macSignKind string

const (
	macSignOff         macSignKind = "off"
	macSignAdhoc       macSignKind = "adhoc"
	macSignSelfSigned  macSignKind = "self-signed"
	macSignDeveloperID macSignKind = "developer-id"
)

// macSignPlan is the resolved sign.macos block for one build.
type macSignPlan struct {
	Kind         macSignKind
	Identity     string // empty for adhoc and off
	Runtime      bool   // hardened runtime (--options runtime)
	Entitlements string // absolute, or empty
	Notarize     bool
	Strict       bool // a missing tool is an error, not a warning
	cfg          MacOSSign
}

var hexIdentity = regexp.MustCompile(`^[0-9A-Fa-f]{40}$`)

var macSignWarn sync.Once

// haveCodesign is a variable so tests can sign with a stand-in on any OS.
var haveCodesign = func() bool { return hasTool("codesign") }

// resolveMacSign decides how this build is signed:
//
//   - mode off: nothing; the bundle keeps the linker's signature (warned).
//   - --skip-sign, mode adhoc, or signing not enabled: ad-hoc.
//   - mode developer-id or self-signed: that, with the identity required.
//   - mode auto (default) with an identity: Developer ID when the name says so
//     (or a SHA-1 with notarize on), any other certificate otherwise.
//   - mode auto without one: fallback adhoc (default, warned) or error; --sign
//     forces error.
func (bc *BuildContext) resolveMacSign() (macSignPlan, error) {
	var cfg MacOSSign
	if bc.pkg != nil && bc.pkg.Sign != nil && bc.pkg.Sign.MacOS != nil {
		cfg = *bc.pkg.Sign.MacOS
	}
	mode := strings.ToLower(strings.TrimSpace(orDefault(cfg.Mode, "auto")))
	fallback := strings.ToLower(strings.TrimSpace(orDefault(cfg.Fallback, "adhoc")))
	switch mode {
	case "auto", "off", "adhoc", "self-signed", "developer-id":
	default:
		return macSignPlan{}, fmt.Errorf("sign.macos.mode %q: use auto, developer-id, self-signed, adhoc or off", cfg.Mode)
	}
	switch fallback {
	case "adhoc", "error":
	default:
		return macSignPlan{}, fmt.Errorf("sign.macos.fallback %q: use adhoc or error", cfg.Fallback)
	}

	plan := macSignPlan{cfg: cfg, Strict: bc.ForceSign || fallback == "error"}
	identity := firstNonEmpty(cfg.Identity, envVal(cfg.IdentityEnv))
	enabled := cfg.Enabled || bc.ForceSign
	switch {
	case mode == "off":
		plan.Kind = macSignOff
		return plan, nil
	case bc.SkipSign || mode == "adhoc":
		plan.Kind = macSignAdhoc
	case mode == "developer-id" || mode == "self-signed":
		if identity == "" {
			return macSignPlan{}, fmt.Errorf("sign.macos.mode is %s but there is no identity: set sign.macos.identity or the env named by identity_env (%s)", mode, orDefault(cfg.IdentityEnv, "none named"))
		}
		plan.Kind, plan.Identity = macSignKind(mode), identity
	case !enabled:
		plan.Kind = macSignAdhoc
	case identity != "":
		plan.Kind, plan.Identity = classifyIdentity(identity, cfg.Notarize), identity
	case plan.Strict:
		return macSignPlan{}, fmt.Errorf("macOS signing has no identity: set sign.macos.identity or %s (sign.macos.fallback is error, or --sign was passed)", orDefault(cfg.IdentityEnv, "identity_env"))
	default:
		plan.Kind = macSignAdhoc
		macSignWarn.Do(func() {
			fmt.Println("==> warning: no macOS signing identity - the bundle is signed ad-hoc. It opens after \"Open Anyway\" in\n" +
				"    System Settings > Privacy & Security, is not notarized, and loses granted permissions on every update.\n" +
				"    Set the identity to sign, or sign.macos.fallback: error to refuse.")
		})
	}

	plan.Runtime = plan.Kind == macSignDeveloperID || plan.Kind == macSignSelfSigned
	if cfg.HardenedRuntime != nil {
		plan.Runtime = *cfg.HardenedRuntime
	}
	if cfg.Notarize {
		if plan.Kind == macSignDeveloperID {
			plan.Notarize = true
		} else if plan.Kind == macSignSelfSigned {
			fmt.Println("==> warning: sign.macos.notarize is on but the identity is not a Developer ID - skipping notarization")
		}
	}
	if cfg.Entitlements != "" && plan.Kind != macSignOff {
		plan.Entitlements = cfg.Entitlements
		if !filepath.IsAbs(plan.Entitlements) {
			plan.Entitlements = filepath.Join(bc.Root, plan.Entitlements)
		}
	}
	return plan, nil
}

// classifyIdentity tells a Developer ID from any other certificate by its name.
// A SHA-1 hash names nothing, so notarize - only possible with a Developer ID -
// decides.
func classifyIdentity(identity string, notarize bool) macSignKind {
	if strings.HasPrefix(identity, "Developer ID Application") || (hexIdentity.MatchString(identity) && notarize) {
		return macSignDeveloperID
	}
	return macSignSelfSigned
}

// signMacBundle signs app inside out: every nested piece of code first, the
// bundle last. Apple advises against signing with --deep, which applies one
// set of options to code that needs different ones.
func signMacBundle(ctx context.Context, bc *BuildContext, plan macSignPlan, app string) error {
	if plan.Kind == macSignOff {
		fmt.Println("==> warning: sign.macos.mode is off - the bundle keeps the Go linker's signature, which Gatekeeper reports as broken")
		return nil
	}
	if !haveCodesign() {
		return signMacBundleElsewhere(ctx, plan, app)
	}
	nested, err := nestedCode(app)
	if err != nil {
		return err
	}
	for _, p := range nested {
		if err := codesignOne(ctx, plan, p, false, ""); err != nil {
			return err
		}
	}
	return codesignOne(ctx, plan, app, true, bc.Identifier)
}

// signMacBundleElsewhere covers a macOS bundle packaged off macOS: rcodesign
// (apple-codesign) can sign ad-hoc there. A certificate needs codesign.
func signMacBundleElsewhere(ctx context.Context, plan macSignPlan, app string) error {
	if plan.Kind != macSignAdhoc {
		return fmt.Errorf("signing with %s needs codesign - package on macOS", plan.Kind)
	}
	if hasTool("rcodesign") {
		fmt.Println("==> rcodesign sign (adhoc): " + filepath.Base(app))
		if out, err := macsig.Run(ctx, "rcodesign", "sign", app); err != nil {
			return fmt.Errorf("rcodesign: %w\n%s", err, out)
		}
		return nil
	}
	if plan.Strict {
		return fmt.Errorf("no codesign or rcodesign to sign %s ad-hoc", filepath.Base(app))
	}
	fmt.Println("==> warning: no codesign or rcodesign - the bundle keeps the Go linker's signature, which Gatekeeper reports as broken. Install rcodesign or package on macOS")
	return nil
}

func codesignArgs(plan macSignPlan, path string, top bool, identifier string) []string {
	identity := plan.Identity
	if plan.Kind == macSignAdhoc {
		identity = "-"
	}
	args := []string{"--force", "--sign", identity}
	if plan.Runtime {
		args = append(args, "--options", "runtime")
	}
	if plan.Kind == macSignDeveloperID {
		args = append(args, "--timestamp") // notarization requires a secure timestamp
	} else {
		args = append(args, "--timestamp=none")
	}
	if top {
		if identifier != "" {
			args = append(args, "--identifier", identifier)
		}
		if plan.Entitlements != "" {
			args = append(args, "--entitlements", plan.Entitlements)
		}
	}
	return append(args, path)
}

// codesignOne signs one path. The identity is never printed: it can be a name
// the logs of a public repository should not carry.
func codesignOne(ctx context.Context, plan macSignPlan, path string, top bool, identifier string) error {
	fmt.Printf("==> codesign (%s): %s\n", plan.Kind, filepath.Base(path))
	out, err := macsig.Run(ctx, "codesign", codesignArgs(plan, path, top, identifier)...)
	if err != nil {
		return fmt.Errorf("codesign %s: %w\n%s", filepath.Base(path), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// nestedBundleExt are the directories codesign signs as a unit.
var nestedBundleExt = map[string]bool{
	".app": true, ".framework": true, ".xpc": true, ".appex": true,
	".bundle": true, ".plugin": true,
}

// nestedCode lists what inside app has to be signed before app itself: nested
// bundles and loose Mach-O files, deepest first. The app's own executable is
// left out - signing the bundle signs it.
func nestedCode(app string) ([]string, error) {
	contents := filepath.Join(app, "Contents")
	mainExe := ""
	if data, err := os.ReadFile(filepath.Join(contents, "Info.plist")); err == nil {
		if name := plistValue(data, "CFBundleExecutable"); name != "" {
			mainExe = filepath.Join(contents, "MacOS", name)
		}
	}
	var out []string
	err := filepath.WalkDir(contents, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == contents || d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			if nestedBundleExt[filepath.Ext(p)] {
				out = append(out, p)
			}
			return nil
		}
		if d.Type().IsRegular() && p != mainExe && isMachO(p) {
			out = append(out, p)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sep := string(filepath.Separator)
	sort.SliceStable(out, func(i, j int) bool {
		di, dj := strings.Count(out[i], sep), strings.Count(out[j], sep)
		if di != dj {
			return di > dj
		}
		return out[i] < out[j]
	})
	return out, nil
}

// isMachO reads the magic number. 0xcafebabe is also a Java class file; a fat
// header's architecture count is small, a class file's version is not.
func isMachO(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var hdr [8]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return false
	}
	switch binary.BigEndian.Uint32(hdr[:4]) {
	case 0xfeedface, 0xfeedfacf, 0xcefaedfe, 0xcffaedfe:
		return true
	case 0xcafebabe, 0xcafebabf:
		n := binary.BigEndian.Uint32(hdr[4:])
		return n > 0 && n < 30
	}
	return false
}

func plistValue(content []byte, key string) string {
	re := regexp.MustCompile(`<key>` + regexp.QuoteMeta(key) + `</key>\s*<string>([^<]*)</string>`)
	if m := re.FindSubmatch(content); m != nil {
		return strings.TrimSpace(string(m[1]))
	}
	return ""
}

// verifyMacBundle proves the bundle just signed is what was asked for, the way
// Gatekeeper reads it. A build that ships a broken signature fails here instead
// of on a user's Mac.
func verifyMacBundle(ctx context.Context, bc *BuildContext, plan macSignPlan, app string) error {
	if plan.Kind == macSignOff {
		return nil
	}
	if !haveCodesign() {
		fmt.Println("==> warning: no codesign - the signature of " + filepath.Base(app) + " is not verified here; run `scorix package --verify-only` on a Mac")
		return nil
	}
	fmt.Println("==> verify signature: " + filepath.Base(app))
	if err := macsig.Verify(ctx, app); err != nil {
		return fmt.Errorf("%s fails codesign --verify --deep --strict: %w", filepath.Base(app), err)
	}
	info, err := macsig.Describe(ctx, app)
	if err != nil {
		return err
	}
	return checkMacSignature(info, plan.Kind, bc.Identifier)
}

// checkMacSignature compares what codesign reports with what was intended.
func checkMacSignature(info macsig.Info, want macSignKind, identifier string) error {
	if identifier != "" && info.Identifier != identifier {
		return fmt.Errorf("signature identifier is %q, want the bundle identifier %q", info.Identifier, identifier)
	}
	if info.LinkerSigned {
		return fmt.Errorf("the bundle still carries only the Go linker's signature")
	}
	ok := false
	switch want {
	case macSignAdhoc:
		ok = info.Kind == macsig.Adhoc
	case macSignSelfSigned:
		ok = info.Kind == macsig.Certificate || info.Kind == macsig.DeveloperID
	case macSignDeveloperID:
		ok = info.Kind == macsig.DeveloperID && info.TeamID != ""
	}
	if !ok {
		return fmt.Errorf("signature is %s, want %s", info.Kind, want)
	}
	return nil
}

// signMacFile signs a flat file - the disk image. Only a Developer ID signature
// on a dmg means anything to Gatekeeper, so the others leave it unsigned.
func signMacFile(ctx context.Context, plan macSignPlan, file string) error {
	if plan.Kind != macSignDeveloperID {
		return nil
	}
	fmt.Printf("==> codesign (%s): %s\n", plan.Kind, filepath.Base(file))
	out, err := macsig.Run(ctx, "codesign", "--force", "--sign", plan.Identity, "--timestamp", file)
	if err != nil {
		return fmt.Errorf("codesign %s: %w\n%s", filepath.Base(file), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// notarizeMac submits a file to Apple notarytool, waits, and staples the ticket.
func notarizeMac(ctx context.Context, bc *BuildContext, plan macSignPlan, file string) error {
	if !plan.Notarize {
		return nil
	}
	cfg := plan.cfg
	args := []string{"notarytool", "submit", file, "--wait"}
	if prof := envVal(cfg.KeychainProfileEnv); prof != "" {
		args = append(args, "--keychain-profile", prof)
	} else {
		id, team, pw := envVal(cfg.AppleIDEnv), envVal(cfg.TeamIDEnv), envVal(cfg.PasswordEnv)
		if id == "" || team == "" || pw == "" {
			return fmt.Errorf("macos notarize: set keychain_profile_env, or apple_id_env + team_id_env + password_env")
		}
		args = append(args, "--apple-id", id, "--team-id", team, "--password", pw)
	}
	if err := runTool(ctx, bc, "xcrun", args, "==> notarytool submit: "+filepath.Base(file)); err != nil {
		return err
	}
	return runTool(ctx, bc, "xcrun", []string{"stapler", "staple", file}, "==> stapler staple: "+filepath.Base(file))
}

// verifyGatekeeper asks Gatekeeper itself, which only a notarized Developer ID
// build passes.
func verifyGatekeeper(ctx context.Context, app, dmg string) error {
	checks := [][]string{{"spctl", "-a", "-t", "exec", "-vv", app}}
	if dmg != "" {
		checks = append(checks,
			[]string{"spctl", "-a", "-t", "open", "--context", "context:primary-signature", "-vv", dmg},
			[]string{"xcrun", "stapler", "validate", dmg})
	}
	for _, c := range checks {
		if _, err := exec.LookPath(c[0]); err != nil {
			return fmt.Errorf("%s not found", c[0])
		}
		fmt.Println("==> " + strings.Join(c[:len(c)-1], " ") + " " + filepath.Base(c[len(c)-1]))
		if out, err := macsig.Run(ctx, c[0], c[1:]...); err != nil {
			return fmt.Errorf("%s: %w\n%s", strings.Join(c[:2], " "), err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}
