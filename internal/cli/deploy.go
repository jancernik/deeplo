package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/jancernik/deeplo/internal/api"
)

func DeployCmd() *cobra.Command {
	var host string
	var pull bool

	cmd := &cobra.Command{
		Use:   "deploy <project>",
		Short: "Force a deploy of a project at its current HEAD commit",
		Long: `Queue an immediate deploy for a project.

With --pull, the deploy first pulls the newest images of services that are not
built locally, so floating tags like latest pick up new releases. A failed pull
leaves the host unchanged.

The deploy also resumes automatic deploys that a rollback paused.

The deploy runs asynchronously in the daemon and prints one run ID per host.
A host that already has the same deploy queued reuses that run.
Use 'deeplo deploys history' to monitor progress.
Use 'deeplo deploys logs -f <run-id>' to follow its output.`,
		Args: exactArg("project", "see your config for project names"),
		RunE: func(cmd *cobra.Command, args []string) error {
			resp, err := daemonClient().Deploy(cmd.Context(), args[0], host, pull)
			if err != nil {
				return err
			}
			printQueuedRuns(cmd, resp)
			return nil
		},
	}

	cmd.Flags().StringVar(&host, "host", "", "deploy to this host only (default: all hosts)")
	cmd.Flags().BoolVar(&pull, "pull", false, "pull the newest images before deploying")
	return cmd
}

func printQueuedRuns(cmd *cobra.Command, resp *api.DeployResponse) {
	out := cmd.OutOrStdout()
	if len(resp.Runs) == 0 {
		fmt.Fprintf(out, "Queued: %s\n", strings.Join(resp.Targets, ", ")) //nolint:errcheck
		return
	}
	writer := newTabWriter(out)
	for _, run := range resp.Runs {
		label := "Queued"
		if run.Joined {
			label = "Already queued"
		}
		fmt.Fprintf(writer, "%s\t%s/%s\t%s\n", label, run.Project, run.Host, run.ID) //nolint:errcheck
	}
	_ = writer.Flush()
	runID := "<run-id>"
	if len(resp.Runs) == 1 {
		runID = resp.Runs[0].ID
	}
	fmt.Fprintf(out, "Run 'deeplo deploys logs -f %s' to follow its output.\n", runID) //nolint:errcheck
}
