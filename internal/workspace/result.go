package workspace

import (
	"archive/tar"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	// FilesDir holds the content of created and modified files inside a result directory.
	FilesDir = "files"
	// RenamedDir holds files under other names, because this system cannot store their own.
	RenamedDir = "renamed"
	// ChangesFile lists every change inside a result directory.
	ChangesFile = "changes.json"

	reportVersion = 2
	incomingFile  = "incoming"
	// Session IDs never start with a dot.
	incomingPrefix = ".incoming-"
	// Files up to this size are compared in memory, so unchanged ones never touch the disk.
	maxInMemory = 1 << 20
)

// ErrHostileArchive means that a sandbox returned something a normal workspace cannot contain.
var ErrHostileArchive = errors.New("the sandbox returned an unsafe archive")

// Limits bounds what a sandbox can make agentopo store on the host.
type Limits struct {
	Entries int
	Bytes   int64
}

// DefaultLimits is generous for real projects and still finite.
func DefaultLimits() Limits {
	return Limits{Entries: 1_000_000, Bytes: 4 << 30}
}

// Kind tells how a file differs from what the sandbox received.
type Kind string

const (
	Created  Kind = "created"
	Modified Kind = "modified"
	Deleted  Kind = "deleted"
)

// Change is one difference between the workspace and its state after the session.
type Change struct {
	Path       string `json:"path"`
	Kind       Kind   `json:"change"`
	SizeBefore *int64 `json:"size_before,omitempty"`
	SizeAfter  *int64 `json:"size_after,omitempty"`
	// SumBefore and SumAfter are SHA-256 checksums of regular files.
	SumBefore  string `json:"sha256_before,omitempty"`
	SumAfter   string `json:"sha256_after,omitempty"`
	Executable bool   `json:"executable,omitempty"`
	// LinkTarget is set for symbolic links, which are listed but never created on the host.
	LinkTarget string `json:"link_target,omitempty"`
	// Withheld marks a path whose host version the sandbox never saw.
	Withheld bool `json:"withheld,omitempty"`
	// SavedAs is where the content is when it could not get its own name in the files directory.
	SavedAs string `json:"saved_as,omitempty"`
	// NotSaved explains why there is no content.
	NotSaved string `json:"not_saved,omitempty"`
}

// Result describes the collected changes of a session.
type Result struct {
	// Dir is empty when nothing changed.
	Dir     string
	Changes []Change
}

type report struct {
	Version   int      `json:"version"`
	Workspace string   `json:"workspace"`
	Changes   []Change `json:"changes"`
	Withheld  []string `json:"withheld,omitempty"`
}

type collector struct {
	base   *Baseline
	limits Limits
	root   *os.Root
	seen   map[string]bool
	// stored holds the place of each saved file, and kept the files that did not change.
	stored  map[string]string
	kept    map[string]bool
	changes []Change
	renamed int
	bytes   int64
}

// Collect reads the archive that a sandbox returned and stores only what differs from base in dir.
// The project folder is only noted down, so work can be saved even when that folder has moved.
// A session that ran several times has one result, so this replaces an earlier one when it succeeds.
func Collect(ctx context.Context, archive io.Reader, base *Baseline, project, dir string, limits Limits) (Result, error) {
	incoming := filepath.Join(filepath.Dir(dir), incomingPrefix+filepath.Base(dir))
	// An interrupted attempt may have left something behind.
	if err := os.RemoveAll(incoming); err != nil {
		return Result{}, fmt.Errorf("clear results dir: %w", err)
	}
	if err := os.MkdirAll(incoming, 0o750); err != nil {
		return Result{}, fmt.Errorf("create result dir: %w", err)
	}
	changes, err := collect(ctx, archive, base, incoming, limits)
	if err == nil && len(changes) > 0 {
		err = writeReport(filepath.Join(incoming, ChangesFile), report{Version: reportVersion, Workspace: project, Changes: changes, Withheld: base.Withheld})
	}
	if err == nil {
		err = replaceResult(incoming, dir, len(changes) > 0)
	}
	if err = errors.Join(err, os.RemoveAll(incoming)); err != nil || len(changes) == 0 {
		return Result{}, err
	}
	return Result{Dir: dir, Changes: changes}, nil
}

// replaceResult leaves the user's own files in ReplacedDir alone. The list of changes goes first and comes back last,
// so an interruption never leaves a list that does not match the files.
func replaceResult(incoming, dir string, changed bool) error {
	names := []string{FilesDir, RenamedDir, ChangesFile}
	for _, name := range slices.Backward(names) {
		if err := os.RemoveAll(filepath.Join(dir, name)); err != nil {
			return fmt.Errorf("replace result: %w", err)
		}
	}
	if !changed {
		// This fails on purpose when replaced files are still in there.
		_ = os.Remove(dir)
		return nil
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("replace result: %w", err)
	}
	for _, name := range names {
		if err := os.Rename(filepath.Join(incoming, name), filepath.Join(dir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("replace result: %w", err)
		}
	}
	return nil
}

func collect(ctx context.Context, archive io.Reader, base *Baseline, dir string, limits Limits) ([]Change, error) {
	// os.Root keeps every write below the result directory, whatever the archive says.
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("open result dir: %w", err)
	}
	defer func() { _ = root.Close() }()
	if err := root.Mkdir(FilesDir, 0o750); err != nil {
		return nil, fmt.Errorf("create files dir: %w", err)
	}

	c := &collector{base: base, limits: limits, root: root, seen: map[string]bool{}, stored: map[string]string{}, kept: map[string]bool{}}
	tr := tar.NewReader(archive)
	for count := 1; ; count++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read workspace archive: %w", err)
		}
		if count > limits.Entries {
			return nil, fmt.Errorf("the workspace has more than %d entries", limits.Entries)
		}
		if err := c.add(hdr, tr); err != nil {
			return nil, err
		}
	}
	c.addDeleted()
	slices.SortFunc(c.changes, func(a, b Change) int { return cmp.Compare(a.Path, b.Path) })
	return c.changes, nil
}

func (c *collector) add(hdr *tar.Header, body io.Reader) error {
	name, err := cleanName(hdr.Name)
	if err != nil || name == "." {
		return err
	}
	if hdr.Typeflag == tar.TypeDir {
		return nil
	}
	if c.seen[name] {
		return fmt.Errorf("%w: %q appears twice", ErrHostileArchive, name)
	}
	c.seen[name] = true
	// Names take memory and space in the report, so they count like content.
	if c.bytes += int64(len(hdr.Name) + len(hdr.Linkname)); c.bytes > c.limits.Bytes {
		return c.tooMuch()
	}

	switch hdr.Typeflag {
	case tar.TypeReg:
		return c.addFile(name, hdr, body)
	case tar.TypeSymlink:
		c.addLink(name, hdr.Linkname)
	case tar.TypeLink:
		return c.addHardLink(name, hdr)
	default:
		c.record(name, Change{NotSaved: "not a regular file"})
	}
	return nil
}

// cleanName turns an archive name into a relative path that stays inside the workspace.
func cleanName(raw string) (string, error) {
	name := path.Clean(raw)
	if raw == "" || path.IsAbs(raw) || name == ".." || strings.HasPrefix(name, "../") || slices.Contains(strings.Split(raw, "/"), "..") {
		return "", fmt.Errorf("%w: path %q", ErrHostileArchive, raw)
	}
	return name, nil
}

func (c *collector) addFile(name string, hdr *tar.Header, body io.Reader) error {
	old, known := c.base.entries[name]
	executable := hdr.Mode&0o111 != 0
	sum := sha256.New()
	unchanged := func() bool {
		return known && old.link == "" && old.size == hdr.Size && old.executable == executable && bytes.Equal(sum.Sum(nil), old.sum[:])
	}
	change := Change{SizeAfter: &hdr.Size, Executable: executable}

	if known && old.size == hdr.Size && hdr.Size <= maxInMemory {
		data, err := io.ReadAll(io.TeeReader(body, sum))
		if err != nil {
			return fmt.Errorf("read %q: %w", name, err)
		}
		if unchanged() {
			c.kept[name] = true
			return nil
		}
		body, sum = bytes.NewReader(data), sha256.New()
	}

	if c.bytes += hdr.Size; c.bytes > c.limits.Bytes {
		return c.tooMuch()
	}
	if err := c.receive(io.TeeReader(body, sum), executable); err != nil {
		return fmt.Errorf("save %q: %w", name, err)
	}
	if unchanged() {
		c.bytes -= hdr.Size
		c.kept[name] = true
		return nil
	}
	change.SumAfter = hex.EncodeToString(sum.Sum(nil))
	place, err := c.store(name)
	if err != nil {
		return fmt.Errorf("save %q: %w", name, err)
	}
	if !strings.HasPrefix(place, FilesDir) {
		change.SavedAs = filepath.ToSlash(place)
	}
	c.record(name, change)
	return nil
}

func (c *collector) tooMuch() error {
	return fmt.Errorf("the sandbox changed more than %d bytes", c.limits.Bytes)
}

// receive writes to a temporary name, because only the full content tells whether the file changed.
func (c *collector) receive(body io.Reader, executable bool) error {
	if err := c.root.Remove(incomingFile); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	mode := fs.FileMode(0o600)
	if executable {
		mode = 0o700
	}
	f, err := c.root.OpenFile(incomingFile, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(f, body)
	return errors.Join(copyErr, f.Close())
}

// store moves the received file to its place and returns that place.
// A file whose name this system cannot hold gets another one, so that no work is lost.
func (c *collector) store(name string) (string, error) {
	// The report is JSON, which cannot hold a name that is not UTF-8.
	if local, err := filepath.Localize(name); err == nil && utf8.ValidString(name) {
		target := filepath.Join(FilesDir, local)
		// Folders and files that differ only in upper and lower case can block each other.
		if c.root.MkdirAll(filepath.Dir(target), 0o750) == nil {
			if _, err := c.root.Lstat(target); errors.Is(err, fs.ErrNotExist) && c.root.Rename(incomingFile, target) == nil {
				c.stored[name] = target
				return target, nil
			}
		}
	}

	c.renamed++
	target := filepath.Join(RenamedDir, fmt.Sprintf("%06d", c.renamed))
	if err := c.root.MkdirAll(RenamedDir, 0o750); err != nil {
		return "", err
	}
	if err := c.root.Rename(incomingFile, target); err != nil {
		return "", err
	}
	c.stored[name] = target
	return target, nil
}

func (c *collector) addLink(name, target string) {
	if old, known := c.base.entries[name]; known && old.link == target {
		return
	}
	c.record(name, Change{LinkTarget: target})
}

// addHardLink handles a second name for a file that came earlier in the archive.
func (c *collector) addHardLink(name string, hdr *tar.Header) error {
	source, err := cleanName(hdr.Linkname)
	if err != nil {
		return err
	}
	if !c.seen[source] {
		return fmt.Errorf("%w: %q links to unknown %q", ErrHostileArchive, name, hdr.Linkname)
	}
	place, saved := c.stored[source]
	switch {
	case saved:
	case c.kept[source]:
		// The content is the host's own unchanged file, so naming it is enough.
		old := c.base.entries[source]
		if old == c.base.entries[name] {
			c.kept[name] = true
			return nil
		}
		c.record(name, Change{SizeAfter: &old.size, Executable: old.executable, NotSaved: fmt.Sprintf("same content as %q", source)})
		return nil
	default:
		c.record(name, Change{NotSaved: fmt.Sprintf("another name for %q, which is not a regular file", source)})
		return nil
	}

	f, err := c.root.Open(place)
	if err != nil {
		return fmt.Errorf("read %q: %w", source, err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("read %q: %w", source, err)
	}
	return c.addFile(name, &tar.Header{Size: info.Size(), Mode: hdr.Mode}, f)
}

func (c *collector) addDeleted() {
	for name := range c.base.entries {
		if !c.seen[name] {
			change := Change{Path: name, Kind: Deleted}
			c.addBefore(&change)
			c.changes = append(c.changes, change)
		}
	}
}

func (c *collector) record(name string, change Change) {
	change.Path, change.Kind = name, Created
	if _, known := c.base.entries[name]; known {
		change.Kind = Modified
		c.addBefore(&change)
	}
	change.Withheld = slices.ContainsFunc(c.base.Withheld, func(w string) bool {
		return name == w || strings.HasPrefix(name, w+"/")
	})
	c.changes = append(c.changes, change)
}

func (c *collector) addBefore(change *Change) {
	if old := c.base.entries[change.Path]; old.link == "" {
		change.SizeBefore, change.SumBefore = &old.size, hex.EncodeToString(old.sum[:])
	}
}

func writeReport(target string, r report) error {
	_ = os.Remove(filepath.Join(filepath.Dir(target), incomingFile))
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return fmt.Errorf("encode changes: %w", err)
	}
	if err := os.WriteFile(target, append(data, '\n'), 0o600); err != nil {
		return fmt.Errorf("write changes: %w", err)
	}
	return nil
}
