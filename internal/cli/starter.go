package cli

import (
	"fmt"
	"os"
	"path/filepath"

	"agentopo/templates"
)

func writeStarterConfig(path string, overwrite bool) (string, error) {
	cleanPath := filepath.Clean(path)
	if !overwrite {
		if _, err := os.Stat(cleanPath); err == nil {
			return "", fmt.Errorf("%s already exists (use --force to overwrite)", cleanPath)
		}
	}
	if err := os.WriteFile(cleanPath, []byte(templates.StarterConfig), 0o600); err != nil {
		return "", fmt.Errorf("write %s: %w", cleanPath, err)
	}
	return cleanPath, nil
}
