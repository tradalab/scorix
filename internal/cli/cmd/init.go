package cmd

import (
	"io"

	"github.com/spf13/cobra"
	"github.com/tradalab/scorix/internal/cli/runner"
)

var initCmd = &cobra.Command{
	Use:   "init [name]",
	Short: "Initialize a new Scorix project",
	Long: "Write a new project: scorix.yaml, idl, main.go, the shell, and the identity no two apps may\n" +
		"share: the MSI upgrade code and the signing keys of the updater, of the apt repository\n" +
		"(needs gpg) and of macOS bundles (self-signed, needs openssl). Public halves go into the\n" +
		"project; private halves go to a folder outside it, one 0600 file per CI secret, and are\n" +
		"never printed. A directory that already has a scorix.yaml keeps the identity it has.",
}

var (
	initDir     string
	initShell   string
	initNoKeys  bool
	initKeysDir string
)

func init() {
	rootCmd.AddCommand(initCmd)
	initCmd.Flags().StringVarP(&initDir, "dir", "d", ".", "project root directory")
	initCmd.Flags().StringVar(&initShell, "shell", "", "frontend scaffold: nextjs | vite-react | vanilla-ts (default nextjs)")
	initCmd.Flags().BoolVar(&initNoKeys, "no-keys", false, "make no signing keys; scorix keygen makes them later")
	initCmd.Flags().StringVar(&initKeysDir, "keys-dir", "", "parent folder of the private keys, outside any repository (default <user config dir>/scorix/keys)")
	jsonCommand(initCmd, func(cmd *cobra.Command, out io.Writer) error {
		var name string
		if args := cmd.Flags().Args(); len(args) > 0 {
			name = args[0]
		}
		return runner.Init(cmd.Context(), runner.InitOptions{
			JSONOut: out,
			Name:    name,
			Dir:     initDir,
			Shell:   initShell,
			NoKeys:  initNoKeys,
			KeysDir: initKeysDir,
		})
	})
}
