package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/jancernik/deeplo/internal/state"
)

func newDeploysLogsCmd() *cobra.Command {
	var follow, exitStatus bool

	cmd := &cobra.Command{
		Use:   "logs <run-id>",
		Short: "Print the log for a deploy run",
		Long: `Print the plain-text log for a specific deploy run.

With --follow, keep printing the log as the run writes it and exit once the
run finishes. Add --exit-status to exit with status 1 when the run failed or
was cancelled.`,
		Args: exactArg("run-id", "see 'deeplo deploys history' for run IDs"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if exitStatus && !follow {
				return fmt.Errorf("--exit-status requires --follow")
			}
			if follow {
				status, err := daemonClient().FollowRunLog(cmd.Context(), args[0], cmd.OutOrStdout())
				if err != nil {
					return err
				}
				if exitStatus && (status == string(state.StatusFailed) || status == string(state.StatusCancelled)) {
					return errSilentExit
				}
				return nil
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
	cmd.Flags().BoolVar(&exitStatus, "exit-status", false, "with --follow, exit with status 1 if the run failed or was cancelled")
	return cmd
}
