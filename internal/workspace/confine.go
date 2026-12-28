package workspace

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const maxLinks = 40

// Confine returns the absolute path of a workspace that a project's file names.
// It refuses a folder outside root, because that file must not hand over the rest of the host.
func Confine(root, dir string) (string, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("resolve %q: %w", root, err)
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(absRoot, dir)
	}
	within, err := Contains(absRoot, dir)
	if err != nil {
		return "", fmt.Errorf("resolve workspace.host: %w", err)
	}
	if !within {
		return "", fmt.Errorf("workspace.host %q is outside the current folder; use --workspace to allow it", dir)
	}
	return filepath.Clean(dir), nil
}

// Contains reports whether path is folder or lies below it, after following every link in both.
func Contains(folder, path string) (bool, error) {
	realFolder, folderErr := resolve(folder)
	realPath, pathErr := resolve(path)
	if err := errors.Join(folderErr, pathErr); err != nil {
		return false, err
	}
	rel, err := filepath.Rel(realFolder, realPath)
	// Paths on different Windows drives have no relative path.
	return err == nil && filepath.IsLocal(rel), nil
}

// resolve follows links itself, because filepath.EvalSymlinks leaves Windows junctions alone.
func resolve(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	for range maxLinks {
		next, found := followFirstLink(path)
		if !found {
			return normalize(path), nil
		}
		path = next
	}
	return "", fmt.Errorf("%q has too many links", path)
}

// normalize turns short Windows names into long ones. Of a path that does not exist, it still does so for the part that does.
func normalize(path string) string {
	existing, rest := path, ""
	for {
		if normal, err := filepath.EvalSymlinks(existing); err == nil {
			return filepath.Join(normal, rest)
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			return path
		}
		existing, rest = parent, filepath.Join(filepath.Base(existing), rest)
	}
}

func followFirstLink(path string) (string, bool) {
	current := filepath.VolumeName(path) + string(filepath.Separator)
	rest := strings.TrimPrefix(path, current)
	for rest != "" {
		name, tail, _ := strings.Cut(rest, string(filepath.Separator))
		current, rest = filepath.Join(current, name), tail
		target, err := os.Readlink(current)
		if err != nil {
			continue
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(current), target)
		}
		return filepath.Join(target, rest), true
	}
	return "", false
}
