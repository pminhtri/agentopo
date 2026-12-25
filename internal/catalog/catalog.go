// Package catalog reads definitions from folders that hold one YAML file for each name.
package catalog

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

const (
	extension   = ".yaml"
	maxFileSize = 1 << 20
)

var namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,30}$`)

// Entry is a definition that can check itself.
type Entry interface {
	Check() error
}

// Load reads every definition in a folder, by file name. A folder that does not exist holds none.
func Load[T Entry](fsys fs.FS, folder string) (map[string]T, error) {
	entries := map[string]T{}
	files, err := fs.ReadDir(fsys, folder)
	if errors.Is(err, fs.ErrNotExist) {
		return entries, nil
	}
	if err != nil {
		return nil, err
	}
	for _, file := range files {
		if file.IsDir() || strings.HasPrefix(file.Name(), ".") {
			continue
		}
		// Ignoring a file such as example.yml would leave the user wondering why it has no effect.
		name, ok := strings.CutSuffix(file.Name(), extension)
		if !ok || !namePattern.MatchString(name) {
			return nil, fmt.Errorf("%s: the file must be named like example%s, in lower case", file.Name(), extension)
		}
		entry, err := read[T](fsys, path.Join(folder, file.Name()))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", file.Name(), err)
		}
		entries[name] = entry
	}
	return entries, nil
}

func read[T Entry](fsys fs.FS, name string) (T, error) {
	var entry T
	file, err := fsys.Open(name)
	if err != nil {
		return entry, err
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, maxFileSize+1))
	if err != nil {
		return entry, err
	}
	if len(data) > maxFileSize {
		return entry, errors.New("the file is too large")
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&entry); err != nil && !errors.Is(err, io.EOF) {
		return entry, fmt.Errorf("decode yaml: %w", err)
	}
	return entry, entry.Check()
}

// Names lists the names of all definitions in order.
func Names[T any](entries map[string]T) string {
	return strings.Join(slices.Sorted(maps.Keys(entries)), ", ")
}
