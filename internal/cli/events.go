package cli

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"agentopo/internal/audit"
	"agentopo/internal/runtime"
)

func newEventsCmd(deps Dependencies) *cobra.Command {
	var sensitive, network bool

	cmd := &cobra.Command{
		Use:   "events <session-id>",
		Short: "Show what an agent did with files",
		Long: "Show the recorded activity of a session, oldest first.\n" +
			"Paths and process names are reported by the sandbox, so a hostile agent can disguise them.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := runtime.ParseSessionID(args[0])
			if err != nil {
				return err
			}
			stateDir, err := deps.StateDir()
			if err != nil {
				return err
			}
			log, err := audit.NewStore(stateDir).Open(id)
			if err != nil {
				return err
			}
			defer func() { _ = log.Close() }()

			events, readErr := readEvents(log, func(e audit.Event) bool {
				switch {
				case sensitive:
					return e.Sensitive
				case network:
					return e.Kind == audit.KindNetConnect
				default:
					return true
				}
			})
			if err := writeEventTable(cmd.OutOrStdout(), events); err != nil {
				return err
			}
			if errors.Is(readErr, io.ErrUnexpectedEOF) {
				say(cmd.ErrOrStderr(), "warning: the log ends in the middle of an event")
				return nil
			}
			return readErr
		},
	}
	cmd.Flags().BoolVar(&sensitive, "sensitive", false, "Show only access to files in fs.deny_read, and missing records")
	cmd.Flags().BoolVar(&network, "network", false, "Show only network connections, and missing records")
	cmd.MarkFlagsMutuallyExclusive("sensitive", "network")
	return cmd
}

// readEvents returns the wanted events and every gap, even when the log is damaged.
func readEvents(log io.Reader, wanted func(audit.Event) bool) ([]audit.Event, error) {
	var events []audit.Event
	dec := audit.NewDecoder(log)
	for {
		e, err := dec.Next()
		if err != nil {
			// Events are stored when sentinel releases them, which is not always in order.
			slices.SortStableFunc(events, func(a, b audit.Event) int { return a.Time.Compare(b.Time) })
			if errors.Is(err, io.EOF) {
				err = nil
			}
			return events, err
		}
		// A gap could hide exactly what the user is looking for.
		if e.Kind == audit.KindGap || wanted(e) {
			events = append(events, e)
		}
	}
}

func writeEventTable(w io.Writer, events []audit.Event) error {
	tw := newTable(w)
	fmt.Fprintln(tw, "TIME\tACTION\tRESULT\tPROCESS\tDETAILS")
	for _, e := range events {
		action, result, process, details := describeEvent(e)
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", e.Time.Local().Format("15:04:05.000"), action, result, printable(process), details)
	}
	return tw.Flush()
}

func describeEvent(e audit.Event) (action, result, process, details string) {
	switch e.Kind {
	case audit.KindSessionStart:
		return "session start", string(e.Coverage), "", fmt.Sprintf("agent=%s image=%s isolation=%s", printable(e.Agent), printable(e.Image), printable(e.Isolation))
	case audit.KindProcessExec:
		return "exec", "", "", printable(e.Exe)
	case audit.KindFileAccess:
		details = printable(e.Path)
		if e.PathUnknown {
			details = "(path not reported)"
		}
		if e.Path == "/" && e.Zone == audit.ZoneSystem {
			details = "(system files)"
		}
		if e.Count > 1 {
			details += fmt.Sprintf(" x%d", e.Count)
		}
		if e.Sensitive {
			details += fmt.Sprintf("  [sensitive: %s]", printable(e.Rule))
		}
		return string(e.Op), string(e.Outcome), e.Process, details
	case audit.KindNetConnect:
		details = printable(e.Host)
		if e.Port != "" {
			details += ":" + printable(e.Port)
		}
		if e.Count > 1 {
			details += fmt.Sprintf(" x%d", e.Count)
		}
		if e.Detail != "" {
			details += "  (" + printable(e.Detail) + ")"
		}
		return "connect", string(e.Outcome), "", details
	case audit.KindFileChange:
		return "changed", string(e.Change), "", printable(e.Path)
	case audit.KindGap:
		return "MISSING", string(e.Reason), "", cmp.Or(lostText(e.Lost), "an unknown number of records")
	case audit.KindSessionEnd:
		if e.ExitCode != nil {
			details = fmt.Sprintf("exit code %d", *e.ExitCode)
		}
		return "session end", string(e.Result), "", details
	default:
		return string(e.Kind), "", "", ""
	}
}

func lostText(lost uint64) string {
	if lost == 0 {
		return ""
	}
	return fmt.Sprintf("%d records", lost)
}

// printable keeps names chosen by the sandbox from controlling the terminal.
func printable(s string) string {
	quoted := strconv.QuoteToGraphic(s)
	if quoted == `"`+s+`"` {
		return s
	}
	return strings.TrimSuffix(strings.TrimPrefix(quoted, `"`), `"`)
}
