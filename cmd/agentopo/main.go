package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"

	"agentopo/internal/cli"
	"agentopo/internal/daemon"
	"agentopo/internal/linuxenv"
	"agentopo/internal/sandbox"
	"agentopo/internal/workspace"
)

// buildVersion comes from Git through the Go toolchain, and is "dev" for a build without that.
func buildVersion() string {
	info, ok := debug.ReadBuildInfo()
	if !ok || info.Main.Version == "" || info.Main.Version == "(devel)" {
		return "dev"
	}
	return info.Main.Version
}

func main() {
	os.Exit(run())
}

func run() int {
	ctx, stop := newSignalContext()
	defer stop()

	root := cli.NewRootCmd(buildVersion(), cli.Dependencies{
		Open:            sandbox.Open,
		OpenEnvironment: linuxenv.Open,
		StateDir:        workspace.DefaultStateDir,
		StartDaemon:     daemon.Start,
		Elevated:        daemon.Elevated,
	})
	if err := root.ExecuteContext(ctx); err != nil {
		if exitErr, ok := errors.AsType[cli.ExitError](err); ok {
			return exitErr.Code
		}
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	return 0
}

func newSignalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}
