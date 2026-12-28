package workspace

import (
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
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode"
)

const maxReportSize = 512 << 20

var (
	// ErrNoResult means that no session changed anything in a folder, or that its result was deleted.
	ErrNoResult = errors.New("no saved changes")
	// ErrTooLarge means that a file is too long to show.
	ErrTooLarge = errors.New("the file is too large to show")
)

// Status tells how a saved change relates to the files on the host now.
type Status string

const (
	// Pending means that the host still has what the sandbox received.
	Pending Status = "pending"
	// Applied means that the host already has the new content.
	Applied Status = "applied"
	// Conflict means that the host has something else, which applying would destroy.
	Conflict Status = "conflict"
	// Blocked means that agentopo never makes this change itself.
	Blocked Status = "blocked"
)

// Item is a saved change, compared with the host.
type Item struct {
	Change
	Status Status
	// Reason explains a conflict or a blocked change.
	Reason string
	// Risk explains how the file could run something on the host later.
	Risk string
}

// StoredResult is the result of one session.
type StoredResult struct {
	SessionID string
	Dir       string
	// Workspace is the folder that the sandbox had a copy of.
	Workspace string
	Changes   []Change
	// Instructions are patterns for files that agents on the host would obey.
	Instructions []string

	stateDir string
}

// OpenResult reads the stored result of a session.
func OpenResult(stateDir, sessionID string) (*StoredResult, error) {
	dir, err := ResultDir(stateDir, sessionID)
	if err != nil {
		return nil, err
	}
	file, err := os.Open(filepath.Join(dir, ChangesFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("session %s: %w", sessionID, ErrNoResult)
	}
	if err != nil {
		return nil, fmt.Errorf("open result: %w", err)
	}
	defer func() { _ = file.Close() }()
	var r report
	if err := json.NewDecoder(io.LimitReader(file, maxReportSize)).Decode(&r); err != nil {
		return nil, fmt.Errorf("read %s of session %s: %w", ChangesFile, sessionID, err)
	}
	if r.Version != reportVersion {
		return nil, fmt.Errorf("another agentopo version saved session %s; copy its files from %s by hand", sessionID, dir)
	}
	damaged := !filepath.IsAbs(r.Workspace) || slices.ContainsFunc(r.Changes, func(c Change) bool {
		name, err := cleanName(c.Path)
		return err != nil || name != c.Path || name == "."
	})
	if damaged {
		return nil, fmt.Errorf("%s of session %s is damaged", ChangesFile, sessionID)
	}
	return &StoredResult{SessionID: sessionID, Dir: dir, Workspace: r.Workspace, Changes: r.Changes, stateDir: stateDir}, nil
}

// LatestResult returns the newest result whose workspace is the given folder or contains it.
func LatestResult(stateDir, folder string) (*StoredResult, error) {
	entries, err := os.ReadDir(filepath.Join(stateDir, resultsDir))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("list results: %w", err)
	}
	type candidate struct {
		id   string
		time time.Time
	}
	var found []candidate
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), incomingPrefix) {
			continue
		}
		if info, err := os.Stat(filepath.Join(stateDir, resultsDir, entry.Name(), ChangesFile)); err == nil {
			found = append(found, candidate{entry.Name(), info.ModTime()})
		}
	}
	slices.SortFunc(found, func(a, b candidate) int { return b.time.Compare(a.time) })
	problems := []error{fmt.Errorf("%s: %w", folder, ErrNoResult)}
	for _, c := range found {
		saved, err := OpenResult(stateDir, c.id)
		if err != nil {
			problems = append(problems, err)
			continue
		}
		if within, err := Contains(saved.Workspace, folder); err == nil && within {
			return saved, nil
		}
	}
	return nil, errors.Join(problems...)
}

// Select returns the changes to the given files and everything below the given folders, or all changes without any.
// Relative paths start at folder when it lies in the workspace, and at the workspace otherwise.
func (r *StoredResult) Select(folder string, paths []string) ([]Change, error) {
	if len(paths) == 0 {
		return r.Changes, nil
	}
	start, err := r.startOf(folder)
	if err != nil {
		return nil, err
	}
	var wanted []string
	for _, p := range paths {
		name := path.Join(start, filepath.ToSlash(p))
		if filepath.IsAbs(p) {
			rel, err := filepath.Rel(r.Workspace, p)
			if err != nil {
				return nil, fmt.Errorf("%q is outside %s", p, r.Workspace)
			}
			name = filepath.ToSlash(rel)
		}
		if !slices.ContainsFunc(r.Changes, func(c Change) bool { return covers(name, c.Path) }) {
			return nil, fmt.Errorf("session %s did not change %q", r.SessionID, p)
		}
		wanted = append(wanted, name)
	}
	var out []Change
	for _, c := range r.Changes {
		if slices.ContainsFunc(wanted, func(name string) bool { return covers(name, c.Path) }) {
			out = append(out, c)
		}
	}
	return out, nil
}

func (r *StoredResult) startOf(folder string) (string, error) {
	realWorkspace, workspaceErr := resolve(r.Workspace)
	realFolder, folderErr := resolve(folder)
	if err := errors.Join(workspaceErr, folderErr); err != nil {
		return "", err
	}
	if rel, err := filepath.Rel(realWorkspace, realFolder); err == nil && filepath.IsLocal(rel) {
		return filepath.ToSlash(rel), nil
	}
	return ".", nil
}

func covers(name, changed string) bool {
	return name == "." || name == changed || strings.HasPrefix(changed, name+"/")
}

// Review compares changes with the host.
func (r *StoredResult) Review(changes []Change) ([]Item, error) {
	rules, err := loadRisks(r.Instructions)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(r.Workspace)
	if err != nil {
		return nil, fmt.Errorf("open workspace: %w", err)
	}
	defer func() { _ = root.Close() }()

	v := &reviewer{result: r, root: root, uses: map[string]int{}, renamed: map[string]string{}, chosen: map[string]bool{}, names: map[string][]string{}, removed: map[string]bool{}}
	for _, c := range r.Changes {
		v.uses[c.Path]++
		if c.Kind != Deleted {
			v.renamed[strings.ToLower(c.Path)] = c.Path
		}
	}
	for _, c := range changes {
		v.chosen[c.Path] = true
	}
	items := make([]Item, len(changes))
	// Deletions come first, because they make room: for a folder, or for a name in other letter case.
	for _, deletions := range []bool{true, false} {
		for i, c := range changes {
			if (c.Kind == Deleted) != deletions {
				continue
			}
			found, err := v.check(c)
			if err != nil {
				return nil, fmt.Errorf("compare %q: %w", c.Path, err)
			}
			items[i] = Item{Change: c, Status: found.status, Reason: found.reason, Risk: rules.find(c)}
		}
	}
	return items, nil
}

// Contents returns the content on the host and in the result, or ErrTooLarge when one is longer than limit.
func (r *StoredResult) Contents(c Change, limit int64) (before, after []byte, err error) {
	host, err := os.OpenRoot(r.Workspace)
	if err != nil {
		return nil, nil, fmt.Errorf("open workspace: %w", err)
	}
	defer func() { _ = host.Close() }()
	if local, err := filepath.Localize(c.Path); err == nil {
		if info, err := host.Lstat(local); err == nil && info.Mode().IsRegular() {
			if before, err = readUpTo(host, local, limit); err != nil {
				return nil, nil, err
			}
		}
	}
	if c.place() == "" {
		return before, nil, nil
	}
	result, err := os.OpenRoot(r.Dir)
	if err != nil {
		return nil, nil, fmt.Errorf("open result: %w", err)
	}
	defer func() { _ = result.Close() }()
	if after, err = readUpTo(result, c.place(), limit); err != nil {
		return nil, nil, err
	}
	return before, after, nil
}

func readUpTo(root *os.Root, name string, limit int64) ([]byte, error) {
	file, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err == nil && int64(len(data)) > limit {
		err = ErrTooLarge
	}
	return data, err
}

// place returns where the content is in the result directory, or "" when there is none.
func (c Change) place() string {
	switch {
	case c.Kind == Deleted, c.NotSaved != "", c.LinkTarget != "":
		return ""
	case c.SavedAs != "":
		return filepath.FromSlash(c.SavedAs)
	default:
		return filepath.Join(FilesDir, filepath.FromSlash(c.Path))
	}
}

type finding struct {
	status Status
	reason string
}

func blocked(format string, args ...any) finding {
	return finding{Blocked, fmt.Sprintf(format, args...)}
}

type reviewer struct {
	result *StoredResult
	root   *os.Root
	// uses counts how often the result has a name.
	uses map[string]int
	// renamed holds the new and changed files by their names in lower case, and chosen the changes under review.
	renamed map[string]string
	chosen  map[string]bool
	// names caches the entries of host folders.
	names map[string][]string
	// removed holds the files that this review will delete, by their names on the host.
	removed map[string]bool
}

func (v *reviewer) check(c Change) (finding, error) {
	if reason := unsupported(c); reason != "" {
		return finding{Blocked, reason}, nil
	}
	if v.uses[c.Path] > 1 {
		return blocked("the sandbox has several files whose names look like this one"), nil
	}
	local, err := filepath.Localize(c.Path)
	if err != nil {
		return blocked("this system does not allow the file name"), nil //nolint:nilerr // The name is the finding.
	}
	actual, found, err := v.locate(c.Path)
	if err != nil || found.status != "" {
		return found, err
	}
	private, err := Contains(v.result.stateDir, filepath.Join(v.result.Workspace, local))
	if err != nil {
		return finding{}, err
	}
	if private {
		return blocked("it belongs to agentopo itself"), nil
	}
	if actual == "" {
		return missing(c), nil
	}
	if c.Kind == Deleted {
		if found, err := v.checkRename(c, actual, local); err != nil || found.status != "" {
			return found, err
		}
	}
	found, err = v.compare(c, local)
	if c.Kind == Deleted && found.status == Pending {
		v.removed[actual] = true
	}
	return found, err
}

// checkRename protects a file whose new name differs only in letter case. Where case does not matter,
// the old name still finds the file.
func (v *reviewer) checkRename(c Change, actual, local string) (finding, error) {
	if actual != c.Path {
		return finding{status: Applied}, nil
	}
	next, ok := v.renamed[strings.ToLower(c.Path)]
	if !ok || v.chosen[next] {
		return finding{}, nil
	}
	old, err := v.root.Lstat(local)
	if err != nil {
		return finding{}, err
	}
	renamed, err := v.root.Lstat(filepath.FromSlash(next))
	if errors.Is(err, fs.ErrNotExist) {
		return finding{}, nil
	}
	if err != nil {
		return finding{}, err
	}
	if os.SameFile(old, renamed) {
		return finding{Conflict, fmt.Sprintf("on this computer, it is the same file as %q; apply both together", next)}, nil
	}
	return finding{}, nil
}

func unsupported(c Change) string {
	segments := strings.Split(c.Path, "/")
	switch {
	case slices.ContainsFunc(segments, isGitFolder):
		return "Git's own files can run programs; commit on this computer after your review"
	case c.LinkTarget != "":
		return "agentopo does not create links"
	case c.NotSaved != "":
		return "its content was not saved: " + c.NotSaved
	case c.SavedAs != "":
		return "this system cannot store the file under its name; its content is in " + RenamedDir + " in the result folder"
	case windowsChangesName(segments):
		return "Windows ignores the dot or space at the end of the name"
	default:
		return ""
	}
}

// windowsChangesName reports names that would lead to another file on this computer.
func windowsChangesName(segments []string) bool {
	return runtime.GOOS == "windows" && slices.ContainsFunc(segments, func(s string) bool { return strings.HasSuffix(s, ".") || strings.HasSuffix(s, " ") })
}

// isGitFolder also catches names that some file systems take for .git, because they ignore invisible characters.
func isGitFolder(name string) bool {
	visible := strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, name)
	return strings.EqualFold(strings.TrimRight(visible, ". "), ".git")
}

// locate returns the name that a file has on the host, or "" when it is not there or will be deleted.
// It looks at every folder on the way, because a link or a second name for a folder leads elsewhere.
func (v *reviewer) locate(name string) (string, finding, error) {
	segments := strings.Split(name, "/")
	actual := "."
	for i, segment := range segments {
		current := path.Join(segments[:i+1]...)
		info, err := v.root.Lstat(filepath.FromSlash(current))
		if errors.Is(err, fs.ErrNotExist) {
			return "", finding{}, nil
		}
		if err != nil {
			return "", finding{}, err
		}
		entry, err := v.listed(path.Dir(current), segment)
		if err != nil {
			return "", finding{}, err
		}
		if entry == "" {
			return "", blocked("%q is another name for something else on this computer", current), nil
		}
		actual = path.Join(actual, entry)
		switch {
		case info.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0:
			return "", blocked("%q is a link on this computer", current), nil
		case v.removed[actual]:
			return "", finding{}, nil
		case i < len(segments)-1 && !info.IsDir():
			return "", finding{Conflict, fmt.Sprintf("%q is a file on this computer", current)}, nil
		default:
		}
	}
	return actual, finding{}, nil
}

// listed returns how a folder itself spells an entry, or "" when it does not list it.
// Windows also finds files under short names, such as GIT~1 for .git.
func (v *reviewer) listed(folder, name string) (string, error) {
	names, ok := v.names[folder]
	if !ok {
		dir, err := v.root.Open(filepath.FromSlash(folder))
		if err != nil {
			return "", err
		}
		defer func() { _ = dir.Close() }()
		if names, err = dir.Readdirnames(-1); err != nil {
			return "", err
		}
		v.names[folder] = names
	}
	if slices.Contains(names, name) {
		return name, nil
	}
	if i := slices.IndexFunc(names, func(n string) bool { return strings.EqualFold(n, name) }); i >= 0 {
		return names[i], nil
	}
	return "", nil
}

func missing(c Change) finding {
	switch c.Kind {
	case Created:
		return finding{status: Pending}
	case Deleted:
		return finding{status: Applied}
	default:
		return finding{Conflict, "you deleted it"}
	}
}

func (v *reviewer) compare(c Change, local string) (finding, error) {
	info, err := v.root.Lstat(local)
	if err != nil {
		return finding{}, err
	}
	if info.IsDir() && c.Kind == Deleted {
		// A folder has taken the place of the file.
		return finding{status: Applied}, nil
	}
	if info.IsDir() {
		return finding{Conflict, "it is a folder on this computer"}, nil
	}
	if !info.Mode().IsRegular() {
		return blocked("it is not a regular file on this computer"), nil
	}
	sum, err := sumOf(v.root, local)
	if err != nil {
		return finding{}, err
	}
	sameMode := runtime.GOOS == "windows" || (info.Mode()&0o111 != 0) == c.Executable
	switch {
	case c.Kind != Deleted && sum == c.SumAfter && sameMode:
		return finding{status: Applied}, nil
	case c.Kind != Created && sum == c.SumBefore:
		return finding{status: Pending}, nil
	case c.Withheld:
		return finding{Conflict, "you have this file, and the sandbox never saw it"}, nil
	case c.Kind == Created:
		return finding{Conflict, "you have another file with this name"}, nil
	default:
		return finding{Conflict, "you changed it too"}, nil
	}
}

func sumOf(root *os.Root, name string) (string, error) {
	file, err := root.Open(name)
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	sum := sha256.New()
	if _, err := io.Copy(sum, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}
