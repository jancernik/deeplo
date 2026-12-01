package cli

import (
	"fmt"

	"github.com/spf13/cobra"
)

func newDeploysLogsCmd() *cobra.Command {
	var follow bool

	cmd := &cobra.Command{
		Use:   "logs <run-id>",
		Short: "Print the log for a deploy run",
		Long: `Print the plain-text log for a specific deploy run.

With --follow, keep printing the log as the run writes it and exit once the
run finishes.`,
		Args: exactArg("run-id", "see 'deeplo deploys history' for run IDs"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if follow {
				_, err := daemonClient().FollowRunLog(cmd.Context(), args[0], cmd.OutOrStdout())
				return err
			}
			log, err := daemonClient().RunLog(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			fmt.Fprint(cmd.OutOrStdout(), log) //nolint:errcheck
			return nil
		},
	}

	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "keep printing until the run finishes")
	return cmd
}
