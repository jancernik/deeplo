package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/jancernik/deeplo/internal/api"
	"github.com/jancernik/deeplo/internal/state"
)

func DeploysCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "deploys",
		Aliases: []string{"deployments"},
		Short:   "Inspect deployments: state, containers, history, and logs",
	}
	cmd.AddCommand(
		newDeploysStateCmd(),
		newDeploysContainersCmd(),
		newDeploysHistoryCmd(),
		newDeploysLogsCmd(),
	)
	return cmd
}

func newDeploysStateCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "state",
		Short: "Show the deploy status of each project and host",
		Long: `Show the deploy status of each configured project and host.

A target is out-of-date when its branch has commits touching its watched
paths that are not deployed yet. A rolled-back target stays on its release
until the next manual deploy.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			resp, err := daemonClient().Status(cmd.Context())
			if err != nil {
				return err
			}
			if err := printStatusTable(cmd, resp); err != nil {
				return err
			}
			checkUpdateNotice(cmd)
			return nil
		},
	}
}

func newDeploysContainersCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "containers",
		Short: "SSH into each host and show observed container state",
		Long: `Ask the daemon to SSH into every configured host and run
'docker compose ps', printing the observed runtime state.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runDeploysContainers(cmd)
		},
	}
}

func printStatusTable(cmd *cobra.Command, status *api.StatusResponse) error {
	if status.Paused {
		errOut := cmd.ErrOrStderr()
		fmt.Fprintln(errOut, "Deploys are paused until the config is fixed:") //nolint:errcheck
		for _, issue := range status.Issues {
			fmt.Fprintf(errOut, "  %s: %s\n", issue.Field, issue.Message) //nolint:errcheck
		}
	}
	out := cmd.OutOrStdout()
	if len(status.Targets) == 0 {
		fmt.Fprintln(out, "No projects configured.") //nolint:errcheck
		return nil
	}

	hasReporting := false
	for _, target := range status.Targets {
		if latest := target.Latest; latest != nil && (latest.ReportToken != "" || latest.ReportStatus != "") {
			hasReporting = true
			break
		}
	}

	writer := newTabWriter(out)
	header := "PROJECT\tHOST\tSTATE\tCOMMIT\tHEAD\tTRIGGER\tWHEN"
	if hasReporting {
		header = "PROJECT\tHOST\tSTATE\tCOMMIT\tHEAD\tTRIGGER\tREPORT\tWHEN"
	}
	fmt.Fprintln(writer, header) //nolint:errcheck
	for _, target := range status.Targets {
		commit, trigger, report, when := "-", "-", "-", "-"
		if latest := target.Latest; latest != nil {
			commit = shortCommit(latest.CommitSha)
			trigger = latest.Trigger()
			when = formatRelativeTime(latest.StartedAt)
			if latest.ReportStatus != "" {
				report = latest.ReportStatus
			} else if latest.ReportError != "" {
				report = "error"
			}
		}
		head := "-"
		if target.Head != "" {
			head = shortCommit(target.Head)
		}
		columns := []string{target.Project, target.Host, target.State, commit, head, trigger}
		if hasReporting {
			columns = append(columns, report)
		}
		fmt.Fprintln(writer, strings.Join(append(columns, when), "\t")) //nolint:errcheck
	}
	if err := writer.Flush(); err != nil {
		return err
	}
	for _, target := range status.Targets {
		if target.Held {
			fmt.Fprintf(cmd.ErrOrStderr(), "Automatic deploys of %s to %s are paused since a rollback. Run 'deeplo deploy %s --host %s' to resume them.\n", //nolint:errcheck
				target.Project, target.Host, target.Project, target.Host)
		}
	}
	return nil
}

func runDeploysContainers(cmd *cobra.Command) error {
	resp, err := daemonClient().Refresh(cmd.Context())
	if err != nil {
		return err
	}

	out := cmd.OutOrStdout()
	if len(resp.Hosts) == 0 {
		fmt.Fprintln(out, "No hosts configured.") //nolint:errcheck
		return nil
	}

	writer := newTabWriter(out)
	fmt.Fprintln(writer, "PROJECT\tHOST\tSERVICE\tSTATE\tSTATUS\tIMAGE") //nolint:errcheck

	var anyError bool
	for _, host := range resp.Hosts {
		if host.Error != "" {
			fmt.Fprintf(cmd.ErrOrStderr(), "ERROR  %s: %s\n", host.Host, host.Error) //nolint:errcheck
			anyError = true
			continue
		}
		for _, project := range host.Projects {
			if project.Error != "" {
				fmt.Fprintf(cmd.ErrOrStderr(), "ERROR  %s/%s: %s\n", project.Project, host.Host, project.Error) //nolint:errcheck
				anyError = true
				continue
			}
			if len(project.Services) == 0 {
				fmt.Fprintf(writer, "%s\t%s\t%s\t%s\t%s\t%s\n", //nolint:errcheck
					project.Project, host.Host, "(none)", "-", "not deployed", "-")
				continue
			}
			for _, service := range project.Services {
				image := service.Image
				if image == "" {
					image = "-"
				}
				fmt.Fprintf(writer, "%s\t%s\t%s\t%s\t%s\t%s\n", //nolint:errcheck
					project.Project, host.Host, service.Service, service.State, service.Status, image)
			}
		}
	}
	_ = writer.Flush()

	if anyError {
		return fmt.Errorf("one or more hosts could not be reached")
	}
	return nil
}

func formatStatus(status state.DeploymentStatus) string {
	switch status {
	case state.StatusSuccess:
		return "success"
	case state.StatusFailed:
		return "failed"
	case state.StatusRunning:
		return "running"
	case state.StatusPending:
		return "pending"
	default:
		return string(status)
	}
}
