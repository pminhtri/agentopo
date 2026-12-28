package cli

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"agentopo/internal/config"
	"agentopo/internal/sandbox"
)

const trustConfigUsage = "Accept everything that the configuration file asks for, without asking; for this run only"

var (
	errNobodyAgrees = errors.New("nobody can agree to these settings here; run the command once in a terminal, or add --trust-config if you know the project")
	errNotAccepted  = errors.New("the settings were not accepted, so nothing was started")
)

// approveConfig asks the user before a project's own file weakens its sandbox in a way that the user has not agreed to.
func (g *globalOptions) approveConfig(cmd *cobra.Command, file string, cfg config.Config, trust bool) error {
	if trust {
		return nil
	}
	if g.isolation != "" {
		// The user has just chosen it, not the project.
		cfg.Isolation = config.Default().Isolation
	}
	stateDir, err := g.deps.StateDir()
	if err != nil {
		return err
	}
	fresh, known, err := sandbox.NewConcessions(stateDir, file, cfg)
	if err != nil || len(fresh) == 0 {
		return err
	}
	writeConcessions(cmd, file, fresh, known)
	if !g.interactive(cmd) {
		return errNobodyAgrees
	}
	agreed, err := ask(cmd, "Do you accept this for the project?")
	if err != nil {
		return err
	}
	if !agreed {
		return errNotAccepted
	}
	return sandbox.Approve(stateDir, file, fresh)
}

func writeConcessions(cmd *cobra.Command, file string, fresh []sandbox.Concession, known bool) {
	out := cmd.ErrOrStderr()
	heading := "asks for less protection than usual"
	if known {
		heading = "asks for more than you have agreed to so far"
	}
	fmt.Fprintf(out, "%s %s:\n", printable(file), heading)
	for len(fresh) > 0 {
		setting := fresh[0].Setting
		end := slices.IndexFunc(fresh, func(c sandbox.Concession) bool { return c.Setting != setting })
		if end < 0 {
			end = len(fresh)
		}
		values := make([]string, 0, end)
		for _, c := range fresh[:end] {
			values = append(values, printable(c.Value))
		}
		label := setting + ": "
		if setting == "fs.deny_read" {
			label = setting + " leaves out: "
		}
		fmt.Fprintf(out, "  %s%s\n      %s\n", label, strings.Join(values, ", "), fresh[0].Effect())
		fresh = fresh[end:]
	}
}
