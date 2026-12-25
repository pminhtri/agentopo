package workspace

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	agentruntime "agentopo/internal/runtime"
)

const (
	modeFile       = 0o644
	modeExecutable = 0o755
)

// Baseline describes exactly what a sandbox received, so later changes can be told apart.
type Baseline struct {
	entries map[string]baseEntry
	// Withheld lists files that stayed on the host because of fs.deny_read.
	Withheld []string
	// Skipped lists entries that are neither files, folders, nor links, such as sockets.
	Skipped []string
}

type baseEntry struct {
	size       int64
	sum        [sha256.Size]byte
	executable bool
	// link is the target of a symbolic link and empty for regular files.
	link string
}

// Snapshot writes the workspace as a tar archive and records what it wrote.
func (s *Source) Snapshot(ctx context.Context, w io.Writer, owner agentruntime.Owner) (*Baseline, error) {
	base := &Baseline{entries: map[string]baseEntry{}}
	tw := tar.NewWriter(w)

	// WalkDir does not follow a symlink or junction at the root unless the path ends with a separator.
	root := s.dir
	if !os.IsPathSeparator(root[len(root)-1]) {
		root += string(filepath.Separator)
	}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if path == root {
			return nil
		}
		rel, err := filepath.Rel(s.dir, path)
		if err != nil {
			return fmt.Errorf("relative path for %q: %w", path, err)
		}
		return s.addEntry(tw, base, filepath.ToSlash(rel), path, d, owner)
	})
	if err != nil {
		return nil, fmt.Errorf("copy workspace: %w", err)
	}
	if err := tw.Close(); err != nil {
		return nil, fmt.Errorf("copy workspace: %w", err)
	}
	return base, nil
}

func (s *Source) addEntry(tw *tar.Writer, base *Baseline, rel, path string, d fs.DirEntry, owner agentruntime.Owner) error {
	info, err := d.Info()
	if err != nil {
		return fmt.Errorf("stat %q: %w", path, err)
	}
	if d.IsDir() && s.isStateDir(info) {
		return filepath.SkipDir
	}
	if _, denied := s.rules.Match(rel); denied {
		base.Withheld = append(base.Withheld, rel)
		if d.IsDir() {
			return filepath.SkipDir
		}
		return nil
	}

	hdr := &tar.Header{Name: rel, ModTime: info.ModTime(), Uid: owner.UID, Gid: owner.GID, Format: tar.FormatPAX}
	switch {
	case d.IsDir():
		hdr.Typeflag, hdr.Name, hdr.Mode = tar.TypeDir, rel+"/", modeExecutable
		return tw.WriteHeader(hdr)
	case d.Type()&fs.ModeSymlink != 0:
		return s.addLink(tw, base, hdr, path)
	case d.Type().IsRegular():
		return addFile(tw, base, hdr, path)
	default:
		// Go reports Windows junctions as irregular files, although they are links.
		if _, err := os.Readlink(path); err == nil {
			return s.addLink(tw, base, hdr, path)
		}
		base.Skipped = append(base.Skipped, rel)
		return nil
	}
}

// addLink copies the link itself. Its target is only text, so it cannot expose a host file.
func (s *Source) addLink(tw *tar.Writer, base *Baseline, hdr *tar.Header, path string) error {
	target, err := os.Readlink(path)
	if err != nil {
		return fmt.Errorf("readlink %q: %w", path, err)
	}
	if filepath.IsAbs(target) {
		// The workspace has another absolute path in the sandbox, so a link inside it must be relative.
		if rel, err := filepath.Rel(s.dir, target); err == nil && filepath.IsLocal(rel) {
			if rel, err = filepath.Rel(filepath.Dir(filepath.Join(s.dir, filepath.FromSlash(hdr.Name))), target); err == nil {
				target = rel
			}
		}
	}
	hdr.Typeflag, hdr.Linkname, hdr.Mode = tar.TypeSymlink, filepath.ToSlash(target), 0o777
	base.entries[hdr.Name] = baseEntry{link: hdr.Linkname}
	return tw.WriteHeader(hdr)
}

func addFile(tw *tar.Writer, base *Baseline, hdr *tar.Header, path string) error {
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return fmt.Errorf("open %q: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat %q: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%q changed while it was copied", path)
	}

	content := bufio.NewReader(f)
	executable := info.Mode().Perm()&0o111 != 0
	if filepath.Separator == '\\' {
		// Windows has no executable bit, so scripts and programs are recognized by how they start.
		start, _ := content.Peek(4)
		executable = bytes.HasPrefix(start, []byte("#!")) || bytes.Equal(start, []byte("\x7fELF"))
	}

	hdr.Typeflag, hdr.Size, hdr.Mode = tar.TypeReg, info.Size(), modeFile
	if executable {
		hdr.Mode = modeExecutable
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	sum := sha256.New()
	if _, err := io.CopyN(io.MultiWriter(tw, sum), content, hdr.Size); err != nil {
		return fmt.Errorf("copy %q: %w", path, err)
	}
	entry := baseEntry{size: hdr.Size, executable: executable}
	sum.Sum(entry.sum[:0])
	base.entries[hdr.Name] = entry
	return nil
}
