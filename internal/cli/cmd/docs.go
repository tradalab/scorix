package cmd

import (
	"io"

	"github.com/spf13/cobra"
	"github.com/tradalab/scorix/internal/cli/runner"
)

var docsCmd = &cobra.Command{
	Use:   "docs [package|contract] [symbol]",
	Short: "Read the scorix documentation of the version this app builds with",
	Long: "With no argument it lists the packages. `scorix docs contract` prints every proto option;\n" +
		"`scorix docs kernel Rule` prints one symbol. The text comes from the module cache, not the network.",
	Args: cobra.MaximumNArgs(2),
}

var docsDir string

func init() {
	rootCmd.AddCommand(docsCmd)
	docsCmd.Flags().StringVarP(&docsDir, "dir", "d", ".", "project root directory")
	jsonCommand(docsCmd, func(cmd *cobra.Command, out io.Writer) error {
		return runner.Docs(cmd.Context(), runner.DocsOptions{JSONOut: out, Dir: docsDir, Topic: cmd.Flags().Arg(0), Symbol: cmd.Flags().Arg(1)})
	})
}
