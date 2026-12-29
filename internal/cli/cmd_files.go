package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"msw/internal/modules/files"
)

func newFilesCmd(g *globals) *cobra.Command {
	cmd := &cobra.Command{Use: "files", Short: "Compare managed files with their sources"}
	var detailed bool
	diff := &cobra.Command{
		Use:   "diff <dest>",
		Short: "Unified diff from the live file to the desired content; sensitive values are masked unless --show-sensitive",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := g.open(cmd, true)
			if err != nil {
				return err
			}
			defer s.Close()
			d, err := files.Diff(cmd.Context(), s.Runtime, args[0])
			if err != nil {
				return err
			}
			if d == "" {
				fmt.Fprintf(cmd.OutOrStdout(), "%s matches its source\n", args[0])
				return nil
			}
			fmt.Fprint(cmd.OutOrStdout(), d)
			if detailed {
				return &ExitError{Code: 2}
			}
			return nil
		},
	}
	diff.Flags().BoolVar(&detailed, "detailed-exitcode", false, "exit 2 when the file differs")
	pull := &cobra.Command{
		Use:   "pull <dest>",
		Short: "Copy the live file back over its source in the repo",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := g.open(cmd, true)
			if err != nil {
				return err
			}
			defer s.Close()
			src, err := files.Pull(cmd.Context(), s.Runtime, args[0])
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Copied %s to %s\n", args[0], src)
			return nil
		},
	}
	cmd.AddCommand(diff, pull)
	return cmd
}
