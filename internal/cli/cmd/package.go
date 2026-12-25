package cmd

import (
	"fmt"
	"io"

	"github.com/spf13/cobra"
	"github.com/tradalab/scorix/internal/cli/runner"
)

var (
	packageDir          string
	packageOS           string
	packageArch         string
	packageFormat       string
	packageTags         []string
	packageSkipFrontend bool
	packageSkipSign     bool
	packageSign         bool
	packageVerifyOnly   string
	packageExpect       string
)

var packageCmd = &cobra.Command{
	Use:     "package",
	Aliases: []string{"pkg"},
	Short:   "Build and package the app into a native installer (msi/nsis/dmg/appimage/deb)",
	Long: "Build and package the app into a native installer.\n\n" +
		"Native installers require their target OS toolchain (WiX for MSI, etc.),\n" +
		"so by default packaging targets the host OS only. Formats: msi (default) and nsis on windows,\n" +
		"dmg on macos, appimage (default) and deb on linux.",
}

func init() {
	jsonCommand(packageCmd, func(cmd *cobra.Command, out io.Writer) error {
		if packageExpect != "" && packageVerifyOnly == "" {
			return fmt.Errorf("--expect goes with --verify-only")
		}
		if packageVerifyOnly != "" {
			res, err := runner.VerifyMacArtifact(cmd.Context(), packageVerifyOnly, packageExpect)
			if out != nil {
				return runner.EmitJSON(out, "package verify", res, err)
			}
			return err
		}
		return runner.Package(cmd.Context(), runner.PackageOptions{
			JSONOut:      out,
			Dir:          packageDir,
			OS:           packageOS,
			Arch:         packageArch,
			Format:       packageFormat,
			Tags:         packageTags,
			SkipFrontend: packageSkipFrontend,
			SkipSign:     packageSkipSign,
			ForceSign:    packageSign,
		})
	})
	rootCmd.AddCommand(packageCmd)
	packageCmd.Flags().StringVarP(&packageDir, "dir", "d", ".", "project root directory")
	packageCmd.Flags().StringVar(&packageOS, "os", "", "target GOOS (default: host / scorix.yaml targets)")
	packageCmd.Flags().StringVar(&packageArch, "arch", "", "target GOARCH (default: host)")
	packageCmd.Flags().StringVar(&packageFormat, "target", "", "installer format (msi|nsis|dmg|appimage|deb); default per-OS")
	packageCmd.Flags().StringSliceVar(&packageTags, "tags", nil, "extra go build tags")
	packageCmd.Flags().BoolVar(&packageSkipFrontend, "skip-frontend", false, "reuse existing .scorix/dist instead of rebuilding the frontend")
	packageCmd.Flags().BoolVar(&packageSkipSign, "skip-sign", false, "skip signing with a certificate and notarization; macOS bundles are still signed ad-hoc")
	packageCmd.Flags().StringVar(&packageVerifyOnly, "verify-only", "", "check the signature of a built .app or .dmg instead of packaging (macOS)")
	packageCmd.Flags().StringVar(&packageExpect, "expect", "", "with --verify-only: the signature it must carry (adhoc|self-signed|developer-id)")
	packageCmd.Flags().BoolVar(&packageSign, "sign", false, "force code signing on (CI opt-in) even if package.sign.<os>.enabled is false; requires the cert env to be set")
}
