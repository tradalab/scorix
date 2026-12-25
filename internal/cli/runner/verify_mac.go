package runner

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/tradalab/scorix/internal/macsig"
)

// VerifyMacResult is what `scorix package --verify-only` found.
type VerifyMacResult struct {
	App        string `json:"app"`
	Kind       string `json:"kind"`
	Identifier string `json:"identifier"`
	TeamID     string `json:"team_id,omitempty"`
	Gatekeeper string `json:"gatekeeper"` // accepted | rejected | skipped
}

// VerifyMacArtifact checks a .app or .dmg someone else built - a CI artifact, a
// download - with the checks `scorix package` runs on its own output: a sound
// signature over the whole bundle and, for a Developer ID, Gatekeeper's verdict.
// expect, if set, is the kind the artifact must carry.
func VerifyMacArtifact(ctx context.Context, path, expect string) (*VerifyMacResult, error) {
	if runtime.GOOS != "darwin" {
		return nil, fmt.Errorf("--verify-only needs macOS: codesign, spctl and hdiutil exist only there")
	}
	var want macSignKind
	switch expect {
	case "":
	case string(macSignAdhoc), string(macSignSelfSigned), string(macSignDeveloperID):
		want = macSignKind(expect)
	default:
		return nil, fmt.Errorf("--expect %q: use adhoc, self-signed or developer-id", expect)
	}

	app, dmg := path, ""
	if strings.EqualFold(filepath.Ext(path), ".dmg") {
		dmg = path
		mnt, err := os.MkdirTemp("", "scorix-verify-*")
		if err != nil {
			return nil, err
		}
		defer os.Remove(mnt)
		if out, err := exec.CommandContext(ctx, "hdiutil", "attach", "-nobrowse", "-readonly", "-mountpoint", mnt, dmg).CombinedOutput(); err != nil {
			return nil, fmt.Errorf("hdiutil attach: %w\n%s", err, out)
		}
		defer func() { _ = exec.Command("hdiutil", "detach", "-quiet", mnt).Run() }()
		matches, _ := filepath.Glob(filepath.Join(mnt, "*.app"))
		if len(matches) != 1 {
			return nil, fmt.Errorf("%s holds %d .app bundles, want 1", filepath.Base(dmg), len(matches))
		}
		app = matches[0]
	}

	if err := macsig.Verify(ctx, app); err != nil {
		return nil, fmt.Errorf("%s fails codesign --verify --deep --strict: %w", filepath.Base(app), err)
	}
	info, err := macsig.Describe(ctx, app)
	if err != nil {
		return nil, err
	}
	res := &VerifyMacResult{App: filepath.Base(app), Kind: string(info.Kind), Identifier: info.Identifier, TeamID: info.TeamID, Gatekeeper: "skipped"}
	fmt.Printf("==> %s: %s signature, identifier %s", res.App, res.Kind, res.Identifier)
	if res.TeamID != "" {
		fmt.Printf(", team %s", res.TeamID)
	}
	fmt.Println()
	if info.LinkerSigned {
		return res, fmt.Errorf("%s carries only the Go linker's signature", res.App)
	}
	if want != "" {
		if err := checkMacSignature(info, want, ""); err != nil {
			return res, err
		}
	}
	// Gatekeeper accepts nothing but a notarized Developer ID; asking it about
	// anything else only restates the kind.
	if info.Kind == macsig.DeveloperID {
		if dmg != "" {
			if out, err := macsig.Run(ctx, "codesign", "--verify", "--strict", dmg); err != nil {
				return res, fmt.Errorf("%s: %w\n%s", filepath.Base(dmg), err, out)
			}
		}
		if err := verifyGatekeeper(ctx, app, dmg); err != nil {
			res.Gatekeeper = "rejected"
			if want == macSignDeveloperID {
				return res, err
			}
			fmt.Println("==> warning: " + err.Error())
		} else {
			res.Gatekeeper = "accepted"
		}
	}
	return res, nil
}
