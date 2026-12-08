package runner

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/tradalab/scorix/internal/cli/template"
)

type windowsPackager struct{}

func (windowsPackager) Package(ctx context.Context, bc *BuildContext) (string, error) {
	if bc.Format == "nsis" {
		return buildNSIS(ctx, bc)
	}
	if bc.Format != "" && bc.Format != "msi" {
		return "", fmt.Errorf("windows: unsupported format %q (msi or nsis)", bc.Format)
	}

	wixPath, err := exec.LookPath("wix")
	if err != nil {
		return "", fmt.Errorf("wix CLI not found in PATH - %s, then verify with `scorix doctor`", wixSetupSteps)
	}

	// WiX sources reference the icon beside the binary, so stage a copy named <ProductName>.ico.
	if bc.IconPath != "" {
		if _, err := os.Stat(bc.IconPath); err == nil {
			dst := filepath.Join(bc.TempDir, bc.ProductName+".ico")
			if err := copyFile(bc.IconPath, dst); err != nil {
				return "", fmt.Errorf("stage icon: %w", err)
			}
		}
	}

	// Sign the executable before it is embedded into the MSI.
	if err := signWindows(ctx, bc, filepath.Join(bc.TempDir, bc.BinaryName)); err != nil {
		return "", err
	}

	wxs := bc.windowsWxsFiles()
	if missing := firstMissing(wxs); missing != "" {
		fmt.Printf("==> WiX sources not found (%s) - scaffolding installer/windows/\n", missing)
		if err := scaffoldWindowsInstaller(bc); err != nil {
			return "", fmt.Errorf("scaffold installer: %w", err)
		}
	}

	// Before the build, not after: a .wxs that hardcodes identity produces a
	// perfectly valid MSI carrying the wrong product, and nothing downstream
	// notices.
	if err := checkWxsIdentity(wxs); err != nil {
		return "", err
	}

	wixVer, err := ensureWixExtensions(ctx, wixPath)
	if err != nil {
		return "", err
	}

	if err := os.MkdirAll(bc.ArtifactDir, 0o755); err != nil {
		return "", err
	}
	artifact := filepath.Join(bc.ArtifactDir, fmt.Sprintf("%s-%s-windows-%s.msi", bc.ProductName, bc.Version, bc.Arch))

	args := append([]string{"build"}, wxs...)
	for _, ext := range wixExtensions {
		args = append(args, "-ext", ext+"/"+wixVer)
	}
	args = append(args,
		"-d", "BinPath="+bc.TempDir,
		"-d", "Manufacturer="+bc.Manufacturer,
		"-d", "ProductName="+bc.ProductName,
		"-d", "ProductDesc="+bc.Description,
		"-d", "ProductVersion="+wixVersion(bc.Version),
		"-d", "UpgradeCode="+bc.upgradeCode(),
		"-d", "HasCLI="+map[bool]string{true: "1", false: "0"}[cliEnabled(bc.cfg)],
		// The shortcut carries this as System.AppUserModelID; the app passes the
		// same string to CreateToastNotifier, and that pair is what makes a toast
		// show the app's own name instead of PowerShell.
		"-d", "Identifier="+firstNonEmpty(bc.Identifier, bc.ProductName),
		"-o", artifact,
	)

	cmd := exec.CommandContext(ctx, wixPath, args...)
	cmd.Dir = bc.Root
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	fmt.Printf("==> wix %s\n", strings.Join(args, " "))
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("wix build: %w", err)
	}

	// WiX leaves a .wixpdb next to the MSI.
	os.Remove(strings.TrimSuffix(artifact, ".msi") + ".wixpdb")

	if err := signWindows(ctx, bc, artifact); err != nil {
		return "", err
	}
	return artifact, nil
}

func (bc *BuildContext) windowsWxsFiles() []string {
	abs := func(p string) string {
		if filepath.IsAbs(p) {
			return p
		}
		return filepath.Join(bc.Root, p)
	}
	if bc.pkg.Windows != nil && len(bc.pkg.Windows.Wxs) > 0 {
		out := make([]string, 0, len(bc.pkg.Windows.Wxs))
		for _, w := range bc.pkg.Windows.Wxs {
			out = append(out, abs(w))
		}
		return out
	}
	return []string{
		filepath.Join(bc.Root, "installer", "windows", "product.wxs"),
		filepath.Join(bc.Root, "installer", "windows", "ui.wxs"),
	}
}

func scaffoldWindowsInstaller(bc *BuildContext) error {
	dest := filepath.Join(bc.Root, "installer", "windows")
	return writeTemplateFS(template.InstallerWindows, dest, scaffoldData(bc))
}

var wixExtensions = []string{"WixToolset.UI.wixext", "WixToolset.Util.wixext"}

const wixSetupSteps = "install the WiX CLI (`dotnet tool install --global wix`), on WiX 7+ accept the OSMF EULA (`wix eula accept wix7`), then add both extensions at the CLI's own version (`wix extension add -g WixToolset.UI.wixext/<v> WixToolset.Util.wixext/<v>`, <v> from `wix --version`)"

func wixCLIVersion(out string) string {
	for _, field := range strings.Fields(out) {
		v, _, _ := strings.Cut(strings.TrimPrefix(field, "v"), "+")
		if v != "" && v[0] >= '0' && v[0] <= '9' && strings.Contains(v, ".") {
			return v
		}
	}
	return ""
}

func installedWixExtensions(out string) map[string]bool {
	have := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 || strings.Contains(line, "(damaged)") {
			continue
		}
		have[f[0]+"/"+strings.TrimPrefix(f[1], "v")] = true
	}
	return have
}

func runWix(ctx context.Context, wixPath string, args ...string) (string, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, wixPath, args...)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	out := strings.TrimSpace(stdout.String() + "\n" + stderr.String())
	if err != nil {
		return "", fmt.Errorf("wix %s: %w: %s - %s", strings.Join(args, " "), err, out, wixSetupSteps)
	}
	return out, nil
}

func missingWixExtensions(ctx context.Context, wixPath string) (string, []string, error) {
	out, err := runWix(ctx, wixPath, "--version")
	if err != nil {
		return "", nil, err
	}
	version := wixCLIVersion(out)
	if version == "" {
		return "", nil, fmt.Errorf("wix --version printed %q, not a version - %s", strings.TrimSpace(out), wixSetupSteps)
	}
	listed, err := runWix(ctx, wixPath, "extension", "list", "-g")
	if err != nil {
		return "", nil, err
	}
	have := installedWixExtensions(listed)
	var missing []string
	for _, ext := range wixExtensions {
		if !have[ext+"/"+version] {
			missing = append(missing, ext+"/"+version)
		}
	}
	return version, missing, nil
}

func ensureWixExtensions(ctx context.Context, wixPath string) (string, error) {
	version, missing, err := missingWixExtensions(ctx, wixPath)
	if err != nil {
		return "", err
	}
	if len(missing) == 0 {
		return version, nil
	}
	for _, ref := range missing {
		fmt.Printf("==> wix extension add -g %s\n", ref)
		if _, err := runWix(ctx, wixPath, "extension", "add", "-g", ref); err != nil {
			return "", err
		}
	}
	if _, still, err := missingWixExtensions(ctx, wixPath); err != nil {
		return "", err
	} else if len(still) > 0 {
		return "", fmt.Errorf("wix extension add -g reported success but wix %s still lists no %s - %s", version, strings.Join(still, ", "), wixSetupSteps)
	}
	return version, nil
}

// wixVersion normalizes a semver-ish string to the numeric x.y.z MSI expects.
func wixVersion(v string) string {
	v = strings.TrimPrefix(v, "v")
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		v = v[:i]
	}
	if v == "" {
		return "0.0.0"
	}
	return v
}

func firstMissing(paths []string) string {
	for _, p := range paths {
		if _, err := os.Stat(p); err != nil {
			return p
		}
	}
	return ""
}
