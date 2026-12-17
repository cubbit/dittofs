package main

import (
	"os"

	"github.com/spf13/cobra"

	"github.com/cubbit/dittofs/test/harness/deadcode"
)

func newDeadcode() *cobra.Command {
	var update bool
	cmd := &cobra.Command{
		Use:   "deadcode",
		Short: "Check functions and methods no entry point or test can reach against test/deadcode/baseline.txt",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			root, err := repoRoot()
			if err != nil {
				return err
			}
			code, err := deadcode.Run(cmd.Context(), root, cmd.OutOrStdout(), cmd.ErrOrStderr(), deadcode.Options{
				Update:      update,
				AllowEmpty:  os.Getenv("ALLOW_EMPTY") == "1",
				AllowShrink: os.Getenv("ALLOW_SHRINK") == "1",
			})
			if err != nil {
				return err
			}
			if code != 0 {
				return exitStatus(code)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&update, "update", false, "rewrite test/deadcode/baseline.txt from the current findings")
	return cmd
}
