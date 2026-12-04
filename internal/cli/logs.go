package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/jancernik/deeplo/internal/client"
)

func LogsCmd() *cobra.Command {
	var options client.LogsOptions

	cmd := &cobra.Command{
		Use:   "logs <project> [service...]",
		Short: "Print the container logs of a project",
		Long: `Print the container logs of a project, from 'docker compose logs' on its host.

Without services, prints the logs of every service in the project. A project
deployed to several hosts needs --host.

For the log of a deploy run, use 'deeplo deploys logs <run-id>'.`,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return fmt.Errorf("missing <project>\n  usage: %s\n  see your config for project names", cmd.UseLine())
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			options.Services = args[1:]
			return daemonClient().Logs(cmd.Context(), args[0], options, cmd.OutOrStdout())
		},
	}

	cmd.Flags().StringVar(&options.Host, "host", "", "host to read from (required when the project has several)")
	cmd.Flags().StringVarP(&options.Tail, "tail", "n", "100", `lines to show from the end of each container's log, or "all"`)
	cmd.Flags().BoolVarP(&options.Follow, "follow", "f", false, "keep printing new log lines")
	return cmd
}
