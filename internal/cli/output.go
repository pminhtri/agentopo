package cli

import (
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strings"
	"text/tabwriter"

	"agentopo/internal/config"
	"agentopo/internal/runtime"
	"agentopo/internal/sandbox"
	"agentopo/internal/workspace"
)

// say writes a line about the session itself, which users can tell apart from what the agent prints.
func say(w io.Writer, format string, args ...any) {
	fmt.Fprintf(w, "[agentopo] "+format+"\n", args...)
}

func writeRunBanner(w io.Writer, runtimeName string, cfg config.Config, info runtime.SandboxInfo) {
	say(w, "session=%s workspace=%s isolation=%s runtime=%s image=%s cpus=%.2g mem=%s pids=%d net=%s(%s)",
		info.SessionID,
		info.WorkspaceHost,
		cfg.Isolation,
		runtimeName,
		cfg.Image,
		cfg.Resources.CPUs,
		cfg.Resources.Memory,
		cfg.Resources.PIDsLimit,
		cfg.Network.Egress,
		info.Network,
	)
}

// writeRunWarnings appears even in quiet mode, because it concerns what protects the user.
func writeRunWarnings(w io.Writer, cfg config.Config) {
	if cfg.Isolation == config.IsolationContainer {
		say(w, "warning: isolation \"container\" shares the host's kernel, and file activity is not recorded")
	}
	if !cfg.FS.Audit {
		say(w, "warning: fs.audit is off, so nothing records what the agent does")
	}
	if cfg.Network.AllowAll {
		say(w, "warning: every public host is allowed, so the agent can send your files anywhere; `agentopo events --network` shows where it connected")
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Env)) {
		if secretName.MatchString(name) {
			say(w, "warning: the agent can read %s from env; use credentials for API keys", name)
		}
	}
}

// writeAgent reports hosts even in quiet mode, because they widen what agentopo.yaml allows.
func writeAgent(w io.Writer, info sandbox.AgentInfo, quiet bool) {
	if len(info.AddedHosts) > 0 {
		say(w, "%s logs in inside the sandbox, so this session also allows: %s", info.Name, strings.Join(info.AddedHosts, ", "))
	}
	if quiet {
		return
	}
	origin := "the newest one"
	if info.Matched {
		origin = "the same as on this machine"
	}
	say(w, "agent=%s version=%s (%s)", info.Name, info.Version, origin)
	if !info.Brokered && info.Provider != "" {
		say(w, "to use an API key that the agent cannot see, add %q to credentials in agentopo.yaml", info.Provider)
	}
	for _, copied := range info.Settings {
		say(w, "copied from ~/%s: %s", copied.File, strings.Join(copied.Keys, ", "))
	}
}

// secretName matches variables that usually hold something the agent should not have.
var secretName = regexp.MustCompile(`(?i)(KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL)S?$`)

func writeRunSummary(w io.Writer, res sandbox.RunResult) {
	if res.SessionID == "" {
		return
	}
	if len(res.Withheld) > 0 {
		say(w, "%d workspace path(s) stayed on the host because of fs.deny_read", len(res.Withheld))
	}
	if len(res.Skipped) > 0 {
		say(w, "%d workspace path(s) were not copied, because they are neither files, folders, nor links", len(res.Skipped))
	}
	if res.Changes.Dir != "" {
		counts := map[workspace.Kind]int{}
		unsaved := 0
		for _, change := range res.Changes.Changes {
			counts[change.Kind]++
			if change.NotSaved != "" {
				unsaved++
			}
		}
		say(w, "changes: %d created, %d modified, %d deleted -> %s",
			counts[workspace.Created], counts[workspace.Modified], counts[workspace.Deleted], res.Changes.Dir)
		if unsaved > 0 {
			say(w, "%d of them could not be saved here; see %s", unsaved, workspace.ChangesFile)
		}
		say(w, "review them with: agentopo diff %s, then: agentopo apply %s", res.SessionID, res.SessionID)
	}
	if res.Recorded {
		say(w, "activity: agentopo events %s", res.SessionID)
	}
	if res.Resumable {
		kept := "files, login, and conversation"
		if res.Home == "" {
			kept = "files, but no login, because the image's user has no home directory"
		}
		say(w, "continue later with: agentopo resume %s (keeps %s)", res.SessionID, kept)
		say(w, "or delete the sandbox with: agentopo rm %s", res.SessionID)
	}
}

func writeSandboxTable(w io.Writer, runtimeName string, sandboxes []runtime.SandboxInfo) error {
	tw := newTable(w)
	fmt.Fprintln(tw, "SESSION\tRUNTIME\tCONTAINER\tIMAGE\tNET\tSTATUS\tWORKSPACE")
	for _, sb := range sandboxes {
		workspace := sb.WorkspaceHost
		if sb.WorkspaceContainer != "" {
			workspace += " -> " + sb.WorkspaceContainer
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			sb.SessionID,
			runtimeName,
			sb.ContainerName,
			sb.Image,
			sb.NetworkEgress,
			sb.Status,
			workspace,
		)
	}
	return tw.Flush()
}

func writeStatsTable(w io.Writer, runtimeName string, snapshots []runtime.SandboxStats) error {
	tw := newTable(w)
	fmt.Fprintln(tw, "SESSION\tRUNTIME\tCPU %\tMEM USAGE / LIMIT\tMEM %\tPIDS")
	for _, st := range snapshots {
		fmt.Fprintf(tw, "%s\t%s\t%.2f%%\t%s / %s\t%.2f%%\t%d\n",
			st.SessionID,
			runtimeName,
			st.CPUPercent,
			runtime.FormatBytes(st.MemoryUsageBytes),
			runtime.FormatBytes(st.MemoryLimitBytes),
			st.MemoryPercent,
			st.PIDs,
		)
	}
	return tw.Flush()
}

func newTable(w io.Writer) *tabwriter.Writer {
	return tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
}
