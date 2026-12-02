package cli

import (
	"errors"
	"fmt"
	"io"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/jancernik/deeplo/internal/utils"
)

var timeNow = time.Now

func newTabWriter(out io.Writer) *tabwriter.Writer {
	return tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
}

func shortCommit(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

func formatRelativeTime(when time.Time) string {
	return utils.RelativeTime(when, timeNow())
}

func exactArg(name, hint string) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		switch {
		case len(args) == 0:
			return fmt.Errorf("missing <%s>\n  usage: %s\n  %s", name, cmd.UseLine(), hint)
		case len(args) > 1:
			return fmt.Errorf("expected a single <%s>, got %d\n  usage: %s", name, len(args), cmd.UseLine())
		}
		return nil
	}
}

// Signals that a command has already printed its own user-facing
// output and main should exit non-zero without printing anything else.
var errSilentExit = errors.New("")

func IsSilentExit(err error) bool { return errors.Is(err, errSilentExit) }
