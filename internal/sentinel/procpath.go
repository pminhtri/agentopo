package sentinel

import (
	"path"
	"regexp"
	"strconv"
	"strings"
)

const (
	maxDescriptors = 1 << 15
	// Linux refuses longer paths, so they never open anything.
	maxFollowedPath = 4096
)

// procLink matches links that lead to something a process already uses, whatever their own location suggests.
var procLink = regexp.MustCompile(`^(?:/proc/(self|thread-self|[0-9]+)(?:/task/[0-9]+)?/(?:(cwd|root)|fd/([0-9]+))|/dev/fd/([0-9]+))$`)

// descriptors remembers which path each process opened under which number. It is a hint, not proof:
// numbers that a process copies, inherits, or receives are unknown here.
type descriptors struct {
	byProcess map[uint32]map[uint64]string
	count     int
}

func (d *descriptors) remember(pid uint32, fd uint64, full string) {
	d.forget(pid, fd)
	if d.count >= maxDescriptors {
		*d = descriptors{}
	}
	if d.byProcess == nil {
		d.byProcess = make(map[uint32]map[uint64]string)
	}
	if d.byProcess[pid] == nil {
		d.byProcess[pid] = make(map[uint64]string)
	}
	d.byProcess[pid][fd] = full
	d.count++
}

func (d *descriptors) forget(pid uint32, fd uint64) {
	if _, ok := d.byProcess[pid][fd]; ok {
		delete(d.byProcess[pid], fd)
		d.count--
	}
}

func (d *descriptors) forgetProcess(pid uint32) {
	d.count -= len(d.byProcess[pid])
	delete(d.byProcess, pid)
}

// follow cleans an absolute path and replaces links under /proc with what they stand for.
// When nothing says where a link leads, known is false and rest is the part after it.
func (d *descriptors) follow(r record, full string) (resolved, rest string, known bool) {
	if len(full) > maxFollowedPath || !strings.Contains(full, "proc") && !strings.Contains(full, "/dev") {
		return cleanNonEmpty(full), "", true
	}
	segments := strings.Split(full, "/")
	current := "/"
	for i, segment := range segments {
		switch segment {
		case "", ".":
			continue
		case "..":
			current = path.Dir(current)
			continue
		default:
		}
		current = path.Join(current, segment)
		link := procLink.FindStringSubmatch(current)
		if link == nil {
			continue
		}
		target, ok := d.target(r, link)
		if !ok {
			return path.Clean(full), path.Join(segments[i+1:]...), false
		}
		current = target
	}
	return current, "", true
}

func (d *descriptors) target(r record, link []string) (string, bool) {
	process, kind, number := link[1], link[2], link[3]+link[4]
	pid := r.pid
	if n, err := strconv.ParseUint(process, 10, 32); err == nil {
		pid = uint32(n)
	}
	switch kind {
	case "root":
		return "/", true
	case "cwd":
		return path.Clean(r.cwd), pid == r.pid && path.IsAbs(r.cwd)
	default:
		fd, err := strconv.ParseUint(number, 10, 64)
		if err != nil {
			return "", false
		}
		target, ok := d.byProcess[pid][fd]
		return target, ok
	}
}
