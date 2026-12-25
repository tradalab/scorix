package cmd

import (
	"io"
	"os"

	"github.com/spf13/cobra"
	"github.com/tradalab/scorix/internal/cli/runner"
)

var (
	keygenDir        string
	keygenAptOut     string
	keygenAptReplace bool
	keygenMacName    string
	keygenMacYears   int
	keygenMacOut     string
)

var keygenCmd = &cobra.Command{
	Use:   "keygen",
	Short: "Generate an Ed25519 keypair for signing auto-update artifacts (same as `keygen updater`)",
	RunE: func(cmd *cobra.Command, args []string) error {
		return runner.KeygenUpdater(keygenDir, cmd.OutOrStdout())
	},
}

var keygenUpdaterCmd = &cobra.Command{
	Use:   "updater",
	Short: "Generate an Ed25519 keypair for signing auto-update artifacts",
	Long: "Print a fresh Ed25519 keypair for modules.updater.public_key_base_64 and the env named in\n" +
		"package.update.sign_key_env. When the app already trusts a key, it says how to rotate\n" +
		"instead of replacing it, since a replaced key stops every installed copy from updating.",
	RunE: func(cmd *cobra.Command, args []string) error {
		return runner.KeygenUpdater(keygenDir, cmd.OutOrStdout())
	},
}

var keygenAptCmd = &cobra.Command{
	Use:   "apt",
	Short: "Create the signing key of the app's apt repository",
	Long: "Create an ed25519 signing key that never expires and has no passphrase, write its public\n" +
		"half to package.linux.apt.public_key, and check it with the same signing step the release\n" +
		"runs. The private half goes to --out (mode 0600, refused inside a repository) or stdout,\n" +
		"for the SCORIX_APT_PRIVATE_KEY secret. Refuses to replace an existing key without --replace.",
}

var keygenMacOSCertCmd = &cobra.Command{
	Use:   "macos-cert",
	Short: "Create a self-signed macOS code signing certificate (.p12) for apps without a Developer ID",
	Long: "Create a self-signed code signing certificate and its .p12 for package.sign.macos.\n" +
		"Gatekeeper still asks once before the first launch, as with an ad-hoc signature, but every\n" +
		"build signed with it is the same app: granted permissions survive updates and the updater\n" +
		"refuses a build signed by anyone else. The .p12 goes to --out (mode 0600, refused inside a\n" +
		"repository) or stdout as base64; its password is printed. Needs openssl.",
}

func init() {
	jsonCommand(keygenMacOSCertCmd, func(cmd *cobra.Command, out io.Writer) error {
		res, err := runner.KeygenMacOSCert(cmd.Context(), runner.KeygenMacOSCertOptions{
			Dir: keygenDir, Name: keygenMacName, Years: keygenMacYears, Out: keygenMacOut, Stdout: os.Stdout,
		})
		if out != nil {
			return runner.EmitJSON(out, "keygen macos-cert", res, err)
		}
		if err != nil {
			return err
		}
		runner.PrintKeygenMacOSCertNextSteps(os.Stdout, res)
		return nil
	})
	keygenMacOSCertCmd.Flags().StringVar(&keygenMacName, "name", "", `certificate name, the signing identity (default "<app> Code Signing")`)
	keygenMacOSCertCmd.Flags().IntVar(&keygenMacYears, "years", 10, "validity in years")
	keygenMacOSCertCmd.Flags().StringVar(&keygenMacOut, "out", "", "file for the .p12, outside any repository (default: print it as base64)")

	jsonCommand(keygenAptCmd, func(cmd *cobra.Command, out io.Writer) error {
		res, err := runner.KeygenApt(cmd.Context(), runner.KeygenAptOptions{
			Dir: keygenDir, Out: keygenAptOut, Replace: keygenAptReplace, Stdout: os.Stdout,
		})
		if out != nil {
			return runner.EmitJSON(out, "keygen apt", res, err)
		}
		if err != nil {
			return err
		}
		runner.PrintKeygenAptNextSteps(os.Stdout, res)
		return nil
	})
	keygenCmd.PersistentFlags().StringVarP(&keygenDir, "dir", "d", ".", "project root directory")
	keygenAptCmd.Flags().StringVar(&keygenAptOut, "out", "", "file for the private key, outside any repository (default: print it)")
	keygenAptCmd.Flags().BoolVar(&keygenAptReplace, "replace", false, "replace an existing public key; every installed .deb stops updating")
	keygenCmd.AddCommand(keygenUpdaterCmd, keygenAptCmd, keygenMacOSCertCmd)
	rootCmd.AddCommand(keygenCmd)
}
