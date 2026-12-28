package workspace

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"agentopo/internal/pathrule"
)

const (
	viewsDir     = "views"
	viewIncoming = ".incoming"
	modeViewed   = 0o400
)

// View is a read-only copy of a sandbox's whole workspace for editors on the host. Nothing is ever read back from it.
// Every update comes from a hostile place, so it gets the same checks as a result.
type View struct {
	root   *os.Root
	folder string
	limits Limits
	unsafe pathrule.Rules
	files  map[string]viewedFile
}

type viewedFile struct {
	sum [sha256.Size]byte
	// stale means that the next update has to store the file, because its content went by before it was found to be new.
	stale bool
}

// ViewUpdate lists what one update did, by paths in the workspace.
type ViewUpdate struct {
	Files   int
	Changed []string
	Removed []string
	// Omitted lists files that are not in the view, because opening the folder could start something, or because this system cannot store them.
	Omitted []string
}

// ViewDir returns the folder with the view of a session.
func ViewDir(stateDir, sessionID string) (string, error) {
	if sessionID == "." || sessionID != filepath.Base(sessionID) || !filepath.IsLocal(sessionID) {
		return "", fmt.Errorf("invalid session id %q", sessionID)
	}
	if strings.TrimSpace(stateDir) == "" {
		return "", errors.New("state directory is required")
	}
	return filepath.Join(stateDir, viewsDir, sessionID), nil
}

// RemoveView deletes the view of a session. A missing one is not an error.
func RemoveView(stateDir, sessionID string) error {
	dir, err := ViewDir(stateDir, sessionID)
	if err != nil {
		return err
	}
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("delete view: %w", err)
	}
	return nil
}

// OpenView prepares the view of a session, whose files are in a folder with the given name.
// It continues an earlier one, so an editor that has it open keeps working.
func OpenView(stateDir, sessionID, name string, limits Limits) (*View, error) {
	dir, err := ViewDir(stateDir, sessionID)
	if err != nil {
		return nil, err
	}
	if name == viewIncoming || name != filepath.Base(name) || !filepath.IsLocal(name) {
		return nil, fmt.Errorf("invalid folder name %q", name)
	}
	unsafe, err := unsafeToOpen()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(dir, name), 0o750); err != nil {
		return nil, fmt.Errorf("create view: %w", err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("open view: %w", err)
	}
	v := &View{root: root, folder: name, limits: limits, unsafe: unsafe, files: map[string]viewedFile{}}
	err = fs.WalkDir(root.FS(), name, func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			v.files[strings.TrimPrefix(path, name+"/")] = viewedFile{stale: true}
		}
		return err
	})
	if err != nil {
		return nil, errors.Join(fmt.Errorf("read view: %w", err), root.Close())
	}
	return v, nil
}

// Dir is the folder to open in an editor.
func (v *View) Dir() string { return filepath.Join(v.root.Name(), v.folder) }

// Close leaves the files in place.
func (v *View) Close() error { return v.root.Close() }

// Update makes the view match a tar archive of the workspace. After an error, some files may still be old.
func (v *View) Update(ctx context.Context, archive io.Reader) (ViewUpdate, error) {
	u := &viewRound{View: v, seen: map[string]bool{}}
	tr := tar.NewReader(archive)
	for count := 1; ; count++ {
		if err := ctx.Err(); err != nil {
			return ViewUpdate{}, err
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return ViewUpdate{}, fmt.Errorf("read workspace archive: %w", err)
		}
		if count > v.limits.Entries {
			return ViewUpdate{}, fmt.Errorf("the workspace has more than %d entries", v.limits.Entries)
		}
		if err := u.add(hdr, tr); err != nil {
			return ViewUpdate{}, err
		}
	}
	// Only a complete archive proves that a file is gone.
	for name := range v.files {
		if u.seen[name] {
			continue
		}
		if err := v.remove(name); err != nil {
			return ViewUpdate{}, fmt.Errorf("update view: %w", err)
		}
		u.result.Removed = append(u.result.Removed, name)
	}
	slices.Sort(u.result.Removed)
	u.result.Files = len(v.files)
	return u.result, nil
}

type viewRound struct {
	*View
	seen   map[string]bool
	bytes  int64
	result ViewUpdate
}

func (u *viewRound) add(hdr *tar.Header, body io.Reader) error {
	name, err := cleanName(hdr.Name)
	if err != nil || name == "." || hdr.Typeflag == tar.TypeDir {
		return err
	}
	if u.bytes += hdr.Size + int64(len(hdr.Name)); u.bytes > u.limits.Bytes {
		return fmt.Errorf("the workspace has more than %d bytes, which is too much to show", u.limits.Bytes)
	}
	segments := strings.Split(name, "/")
	if slices.ContainsFunc(segments, isGitFolder) {
		// It has thousands of files that nobody reads, and settings that start programs.
		return nil
	}
	_, unsafe := u.unsafe.Match(name)
	if _, err := filepath.Localize(name); err != nil || unsafe || windowsChangesName(segments) {
		return u.omit(name)
	}
	switch hdr.Typeflag {
	case tar.TypeReg:
		return u.addFile(name, hdr.Size, body)
	case tar.TypeLink:
		return u.addHardLink(name, hdr.Linkname)
	default:
		return u.omit(name)
	}
}

// omit does not mark the name as seen, so an earlier version of the file goes away.
func (u *viewRound) omit(name string) error {
	u.result.Omitted = append(u.result.Omitted, name)
	return nil
}

// addHardLink shows a second name of a file that came earlier in the archive.
func (u *viewRound) addHardLink(name, target string) error {
	source, err := cleanName(target)
	if err != nil {
		return err
	}
	if !u.seen[source] || u.files[source].stale {
		return u.omit(name)
	}
	file, err := u.root.Open(u.place(source))
	if err != nil {
		return fmt.Errorf("update view: %w", err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("update view: %w", err)
	}
	if u.bytes += info.Size(); u.bytes > u.limits.Bytes {
		return fmt.Errorf("the workspace has more than %d bytes, which is too much to show", u.limits.Bytes)
	}
	return u.addFile(name, info.Size(), file)
}

func (u *viewRound) addFile(name string, size int64, body io.Reader) error {
	old, known := u.files[name]
	if !known {
		// Another name leads to the same place, for example one in other letter case. A folder may also still be in the way.
		if _, err := u.root.Lstat(u.place(name)); !errors.Is(err, fs.ErrNotExist) {
			return u.omit(name)
		}
	}
	sum := sha256.New()
	content := io.TeeReader(body, sum)
	if known && !old.stale {
		if size > maxInMemory {
			// Storing it every time would wear out the disk, so a changed file has to wait for the next update.
			if _, err := io.Copy(io.Discard, content); err != nil {
				return fmt.Errorf("read %q: %w", name, err)
			}
			old.stale = !bytes.Equal(sum.Sum(nil), old.sum[:])
			u.files[name], u.seen[name] = old, true
			return nil
		}
		data, err := io.ReadAll(content)
		if err != nil {
			return fmt.Errorf("read %q: %w", name, err)
		}
		if bytes.Equal(sum.Sum(nil), old.sum[:]) {
			u.seen[name] = true
			return nil
		}
		content = bytes.NewReader(data)
	}

	if u.root.MkdirAll(filepath.Dir(u.place(name)), 0o750) != nil {
		// A file that is now a folder makes room at the end of this update.
		return u.omit(name)
	}
	if err := u.store(name, content); err != nil {
		return fmt.Errorf("show %q: %w", name, err)
	}
	next := viewedFile{}
	sum.Sum(next.sum[:0])
	u.files[name], u.seen[name] = next, true
	u.result.Changed = append(u.result.Changed, name)
	return nil
}

func (v *View) place(name string) string {
	return filepath.Join(v.folder, filepath.FromSlash(name))
}

// store replaces a file in one step, so an editor never sees half of it.
func (v *View) store(name string, content io.Reader) error {
	if err := v.discard(viewIncoming); err != nil {
		return err
	}
	f, err := v.root.OpenFile(viewIncoming, os.O_CREATE|os.O_EXCL|os.O_WRONLY, modeViewed)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(f, content)
	if err := errors.Join(copyErr, f.Close()); err != nil {
		return err
	}
	if err := v.unlock(v.place(name)); err != nil {
		return err
	}
	return v.root.Rename(viewIncoming, v.place(name))
}

func (v *View) remove(name string) error {
	place := v.place(name)
	if err := v.discard(place); err != nil {
		return err
	}
	delete(v.files, name)
	for dir := filepath.Dir(place); dir != v.folder && v.root.Remove(dir) == nil; {
		dir = filepath.Dir(dir)
	}
	return nil
}

func (v *View) discard(place string) error {
	if err := errors.Join(v.unlock(place), v.root.Remove(place)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// unlock lets Windows replace or delete a read-only file.
func (v *View) unlock(place string) error {
	if err := v.root.Chmod(place, 0o600); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
