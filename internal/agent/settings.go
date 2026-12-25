package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

const (
	maxSettingsFile  = 1 << 20
	maxSettingLength = 200
)

// SettingsFile names a JSON file in the user's home directory and what may be copied from it.
type SettingsFile struct {
	File string `yaml:"file"`
	// Keep lists top-level keys. List only plain preferences, never one that can hold a secret, a command, or a path.
	Keep []string `yaml:"keep"`
}

// Copied is the part of a settings file that a sandbox receives.
type Copied struct {
	File    string
	Keys    []string
	Content string
}

// ReadSettings copies the listed preferences from the user's home directory.
// It takes only plain values, because objects and lists could carry commands or secrets.
func (a Agent) ReadSettings(home string) ([]Copied, error) {
	var copied []Copied
	for _, s := range a.Settings {
		all, err := readObject(filepath.Join(home, filepath.FromSlash(s.File)))
		if err != nil {
			return nil, fmt.Errorf("read settings ~/%s: %w", s.File, err)
		}
		kept := map[string]any{}
		var keys []string
		for _, key := range s.Keep {
			if value, ok := all[key]; ok && isPlain(value) {
				kept[key] = value
				keys = append(keys, key)
			}
		}
		if len(keys) == 0 {
			continue
		}
		content, err := json.MarshalIndent(kept, "", "  ")
		if err != nil {
			return nil, fmt.Errorf("encode settings: %w", err)
		}
		copied = append(copied, Copied{File: s.File, Keys: keys, Content: string(content) + "\n"})
	}
	return copied, nil
}

func readObject(path string) (map[string]any, error) {
	f, err := os.Open(filepath.Clean(path))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxSettingsFile+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxSettingsFile {
		return nil, errors.New("the file is too large")
	}
	var all map[string]any
	if err := json.Unmarshal(data, &all); err != nil {
		// The error could quote the file, which may hold secrets.
		return nil, errors.New("the file is not a JSON object")
	}
	return all, nil
}

func isPlain(value any) bool {
	switch v := value.(type) {
	case bool, float64:
		return true
	case string:
		return len(v) <= maxSettingLength && !strings.ContainsFunc(v, func(r rune) bool { return r < ' ' })
	default:
		return false
	}
}
