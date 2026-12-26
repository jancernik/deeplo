package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/jancernik/deeplo/internal/api"
)

func RollbackCmd() *cobra.Command {
	var host, release string
	var list bool
	cmd := &cobra.Command{
		Use:   "rollback <project>",
		Short: "Return a project to an earlier release",
		Long: `Queue a rollback of a project to an earlier successful deploy.

Each host returns to its previous release, or to its last good one when the
latest deploy failed. A rollback that failed is tried again, unless --to picks
another release. The rollback restores the repo files and the exact images
of the release, without pulling or building. Volumes, databases and
persist_files keep their current contents.

A rollback pauses the automatic deploys of the project on its hosts.
Use 'deeplo deploy <project>' to deploy the current HEAD and resume them.`,
		Args: exactArg("project", "see your config for project names"),
		RunE: func(cmd *cobra.Command, args []string) error {
			// An unset script variable must not widen the rollback to every host.
			for _, name := range []string{"host", "to"} {
				if flag := cmd.Flags().Lookup(name); flag.Changed && flag.Value.String() == "" {
					return fmt.Errorf("--%s needs a value", name)
				}
			}
			if list {
				resp, err := daemonClient().Releases(cmd.Context(), args[0], host)
				if err != nil {
					return err
				}
				return printReleases(cmd, resp)
			}
			resp, err := daemonClient().Rollback(cmd.Context(), args[0], host, release)
			if err != nil {
				return err
			}
			printQueuedRuns(cmd, resp)
			resume := "deeplo deploy " + args[0]
			if (host != "" || release != "") && len(resp.Runs) == 1 {
				resume += " --host " + resp.Runs[0].Host
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Automatic deploys are paused. Run '%s' to resume them.\n", resume) //nolint:errcheck
			return nil
		},
	}
	cmd.Flags().StringVar(&host, "host", "", "roll back on this host only (default: all hosts)")
	cmd.Flags().StringVar(&release, "to", "", "release to return to (default: the previous one)")
	cmd.Flags().BoolVar(&list, "list", false, "list the releases without rolling back")
	cmd.MarkFlagsMutuallyExclusive("list", "to")
	return cmd
}

func printReleases(cmd *cobra.Command, resp *api.ReleasesResponse) error {
	out := cmd.OutOrStdout()
	if len(resp.Releases) == 0 {
		fmt.Fprintln(out, "No releases recorded yet.") //nolint:errcheck
		return nil
	}
	writer := newTabWriter(out)
	fmt.Fprintln(writer, "HOST\tRELEASE\tCOMMIT\tCURRENT\tWHEN") //nolint:errcheck
	for _, release := range resp.Releases {
		current := "-"
		if release.Current {
			current = "yes"
		}
		fmt.Fprintf(writer, "%s\t%s\t%s\t%s\t%s\n", //nolint:errcheck
			release.Host, release.ID, shortCommit(release.CommitSha), current, formatRelativeTime(release.CreatedAt))
	}
	return writer.Flush()
}
