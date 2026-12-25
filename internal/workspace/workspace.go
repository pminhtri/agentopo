// Package workspace copies a project into a sandbox and collects what changed there.
package workspace

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"agentopo/internal/pathrule"
)

const resultsDir = "results"

// DefaultStateDir returns the default host state directory (~/.agentopo).
func DefaultStateDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve user home dir: %w", err)
	}
	return filepath.Join(home, ".agentopo"), nil
}

// Source is a host folder whose content may be copied into a sandbox. It is never written to.
type Source struct {
	dir      string
	stateDir string
	rules    pathrule.Rules
}

// Open checks the workspace folder and compiles the rules for files that stay on the host.
func Open(dir, stateDir string, denyRead []string) (*Source, error) {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("resolve workspace path %q: %w", dir, err)
	}
	info, err := os.Stat(absDir)
	if err != nil {
		return nil, fmt.Errorf("stat workspace %q: %w", absDir, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("workspace %q is not a directory", absDir)
	}
	private, err := Contains(stateDir, absDir)
	if err != nil {
		return nil, fmt.Errorf("resolve workspace path %q: %w", dir, err)
	}
	if private {
		return nil, fmt.Errorf("workspace %q holds agentopo's own data, including keys", absDir)
	}
	rules, err := pathrule.Compile(denyRead)
	if err != nil {
		return nil, fmt.Errorf("fs.deny_read: %w", err)
	}
	return &Source{dir: absDir, stateDir: stateDir, rules: rules}, nil
}

// Dir returns the absolute path of the workspace folder.
func (s *Source) Dir() string {
	return s.dir
}

// ResultDir returns where the changes of a session are collected.
func ResultDir(stateDir, sessionID string) (string, error) {
	// Collect may delete this directory, so it must be a direct child of the results directory.
	if sessionID == "." || sessionID != filepath.Base(sessionID) || !filepath.IsLocal(sessionID) {
		return "", fmt.Errorf("invalid session id %q", sessionID)
	}
	if strings.TrimSpace(stateDir) == "" {
		return "", errors.New("state directory is required")
	}
	return filepath.Join(stateDir, resultsDir, sessionID), nil
}

// isStateDir reports whether an entry is the agentopo state directory, which must not be copied into a sandbox.
func (s *Source) isStateDir(info fs.FileInfo) bool {
	// Compare identity, not paths: a linked workspace root can reach the state directory under another name.
	state, err := os.Stat(s.stateDir)
	return err == nil && os.SameFile(state, info)
}
