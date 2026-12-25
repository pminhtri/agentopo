package workspace

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"time"
)

// ReplacedDir holds the host's own versions of files that Apply replaced or deleted.
const ReplacedDir = "replaced"

// ErrOutdated means that the host changed after a review.
var ErrOutdated = errors.New("files on this computer changed after the review")

// Apply makes the pending changes of a review on the host, all of them or none.
// It returns the folder with the previous versions, or "" when nothing was replaced.
func (r *StoredResult) Apply(ctx context.Context, reviewed []Item, now time.Time) (string, error) {
	var changes []Change
	for _, item := range reviewed {
		if item.Status == Pending {
			changes = append(changes, item.Change)
		}
	}
	// The user may have taken a while to decide.
	items, err := r.Review(changes)
	if err != nil {
		return "", err
	}
	for _, item := range items {
		if item.Status != Pending {
			return "", fmt.Errorf("%w: %q", ErrOutdated, item.Path)
		}
	}

	host, err := os.OpenRoot(r.Workspace)
	if err != nil {
		return "", fmt.Errorf("open workspace: %w", err)
	}
	defer func() { _ = host.Close() }()
	result, err := os.OpenRoot(r.Dir)
	if err != nil {
		return "", fmt.Errorf("open result: %w", err)
	}
	defer func() { _ = result.Close() }()

	a := &applier{host: host, result: result, backup: filepath.Join(ReplacedDir, now.Format("20060102-150405.000"))}
	for _, deletions := range []bool{true, false} {
		for _, c := range changes {
			if (c.Kind == Deleted) != deletions {
				continue
			}
			err := ctx.Err()
			if err == nil {
				err = a.apply(c)
			}
			if err != nil {
				return "", errors.Join(fmt.Errorf("apply %q: %w", c.Path, err), a.undo())
			}
		}
	}
	if !a.replaced {
		return "", nil
	}
	return filepath.Join(r.Dir, a.backup), nil
}

type applier struct {
	host, result *os.Root
	// backup is a folder in the result.
	backup   string
	replaced bool
	// steps undo what was done, last one first.
	steps []func() error
}

func (a *applier) undo() error {
	var errs []error
	for _, step := range slices.Backward(a.steps) {
		errs = append(errs, step())
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("the earlier changes could not all be undone; the previous files are in %s of the result: %w", a.backup, err)
	}
	return nil
}

// version is one content of a file and where to take it from.
type version struct {
	root *os.Root
	name string
	sum  string
	mode fs.FileMode
	// exact keeps the mode as it is instead of leaving it to the umask.
	exact bool
}

func (a *applier) apply(c Change) error {
	name, err := filepath.Localize(c.Path)
	if err != nil {
		return err
	}
	next := version{root: a.result, name: c.place(), sum: c.SumAfter, mode: modeFile}
	if c.Kind == Created {
		// A file that appeared after the review must survive.
		if _, err := a.host.Lstat(name); !errors.Is(err, fs.ErrNotExist) {
			return errors.Join(ErrOutdated, err)
		}
		a.steps = append(a.steps, func() error { return a.discard(name) })
	} else {
		if next.mode, err = a.keep(name, c.SumBefore); err != nil {
			return err
		}
		next.exact = true
	}
	if c.Kind == Deleted {
		return a.remove(name)
	}
	next.mode &^= 0o111
	if c.Executable {
		next.mode |= (next.mode & 0o444) >> 2
	}
	return a.install(next, name)
}

// keep saves the host's version, whose content must still be what the review saw, and returns its mode.
func (a *applier) keep(name, sum string) (fs.FileMode, error) {
	info, err := a.host.Lstat(name)
	if err != nil {
		return 0, err
	}
	old := version{root: a.result, name: filepath.Join(a.backup, name), sum: sum, mode: info.Mode().Perm(), exact: true}
	if err := a.result.MkdirAll(filepath.Dir(old.name), 0o750); err != nil {
		return 0, err
	}
	if err := copyFile(version{root: a.host, name: name, sum: sum, mode: 0o600}, a.result, old.name); err != nil {
		return 0, err
	}
	a.replaced = true
	a.steps = append(a.steps, func() error { return a.restore(old, name) })
	return old.mode, nil
}

// restore leaves a file alone that was not replaced after all, for example because another program had it open.
func (a *applier) restore(old version, name string) error {
	if sum, err := sumOf(a.host, name); err == nil && sum == old.sum {
		return a.host.Chmod(name, old.mode)
	}
	return a.install(old, name)
}

// unlock lets Windows replace or delete a read-only file. Elsewhere, only the folder decides that.
func (a *applier) unlock(name string) error {
	if runtime.GOOS != "windows" {
		return nil
	}
	info, err := a.host.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil || info.Mode()&0o200 != 0 {
		return err
	}
	return a.host.Chmod(name, 0o600)
}

func (a *applier) remove(name string) error {
	if err := a.unlock(name); err != nil {
		return err
	}
	if err := a.host.Remove(name); err != nil {
		return err
	}
	// Git and the result know folders only through their files, so an empty one goes with its last file.
	for dir := filepath.Dir(name); dir != "." && a.host.Remove(dir) == nil; {
		dir = filepath.Dir(dir)
	}
	return nil
}

// install puts a file in place in one step, so an interruption never leaves half of it.
func (a *applier) install(v version, name string) error {
	if err := a.host.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		return err
	}
	temporary := filepath.Join(filepath.Dir(name), ".agentopo-"+rand.Text())
	if err := copyFile(v, a.host, temporary); err != nil {
		return errors.Join(err, a.discard(temporary))
	}
	if err := errors.Join(a.unlock(name), a.host.Rename(temporary, name)); err != nil {
		return errors.Join(err, a.discard(temporary))
	}
	return nil
}

// discard deletes a file that may not exist.
func (a *applier) discard(name string) error {
	if err := a.remove(name); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// copyFile fails unless the content has the expected checksum.
func copyFile(v version, to *os.Root, target string) error {
	in, err := v.root.Open(v.name)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := to.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, v.mode)
	if err != nil {
		return err
	}
	sum := sha256.New()
	_, copyErr := io.Copy(io.MultiWriter(out, sum), in)
	if copyErr == nil && v.exact {
		copyErr = out.Chmod(v.mode)
	}
	if err := errors.Join(copyErr, out.Close()); err != nil {
		return err
	}
	if hex.EncodeToString(sum.Sum(nil)) != v.sum {
		return ErrOutdated
	}
	return nil
}
