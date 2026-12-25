package linuxenv

import (
	"archive/tar"
	"compress/bzip2"
	"compress/gzip"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"path/filepath"
	"runtime"
	"strings"
)

const (
	// RuntimeName is the Docker runtime that starts gVisor sandboxes watched by sentinel.
	RuntimeName = "agentopo-gvisor"

	libDir     = "/usr/local/lib/agentopo"
	etcDir     = "/etc/agentopo"
	markerFile = etcDir + "/environment"
	readyFile  = etcDir + "/ready"
	traceFile  = etcDir + "/trace.json"

	runscPath    = libDir + "/gvisor/runsc"
	sentinelPath = libDir + "/sentinel"
	selftestPath = libDir + "/selftest.sh"

	markerPrefix = "agentopo-environment "
)

//go:embed files
var embeddedFiles embed.FS

// embeddedSentinel holds the Linux binaries that `task sentinel:build` puts into dist.
//
//go:embed all:dist
var embeddedSentinel embed.FS

// file is one file that setup installs, with an absolute Linux path.
type file struct {
	path string
	mode int64
	data []byte
}

// Sentinel returns the sentinel binary for sandboxes on this machine.
func Sentinel() ([]byte, error) {
	return readSentinel(runtime.GOARCH)
}

func readSentinel(arch string) ([]byte, error) {
	data, err := embeddedSentinel.ReadFile("dist/sentinel-" + arch)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("this agentopo binary was built without sentinel for %s; build it with `task build`", arch)
	}
	return data, err
}

func embedded(name, target string, mode int64) (file, error) {
	data, err := embeddedFiles.ReadFile("files/" + name)
	if err != nil {
		return file{}, fmt.Errorf("read embedded file: %w", err)
	}
	text := strings.ReplaceAll(string(data), "@APT_SNAPSHOT@", aptSnapshot)
	return file{path: target, mode: mode, data: []byte(text)}, nil
}

// fingerprint identifies the exact environment that this agentopo version installs.
func fingerprint(p pins, files []file) string {
	sum := sha256.New()
	fmt.Fprintf(sum, "%s %s\n", p.ubuntu.digest, p.gvisor.digest)
	for _, f := range files {
		fmt.Fprintf(sum, "%s %o %d\n", f.path, f.mode, len(f.data))
		sum.Write(f.data)
	}
	return hex.EncodeToString(sum.Sum(nil))
}

func marker(id string) string {
	return markerPrefix + id + "\n"
}

// writeRootfs combines the Ubuntu base, gVisor, and agentopo's files into one uncompressed archive.
// The marker is part of it, so the distro is recognizable from its first moment.
func writeRootfs(out io.Writer, ubuntu, gvisor io.Reader, files []file) error {
	replaced := make(map[string]bool, len(files))
	dirs := map[string]bool{}
	for _, f := range files {
		name := strings.TrimPrefix(f.path, "/")
		replaced[name] = true
		for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
			dirs[dir] = true
		}
	}

	tw := tar.NewWriter(out)
	base, err := gzip.NewReader(ubuntu)
	if err != nil {
		return fmt.Errorf("open Ubuntu base: %w", err)
	}
	err = eachEntry(base, func(hdr *tar.Header, body io.Reader) error {
		name := path.Clean(hdr.Name)
		if replaced[name] {
			return nil
		}
		// A directory that already exists keeps its own permissions, and usr-merge links stay links.
		delete(dirs, name)
		return copyEntry(tw, hdr, body)
	})
	if err != nil {
		return fmt.Errorf("copy Ubuntu base: %w", err)
	}

	dirs[strings.TrimPrefix(path.Dir(runscPath), "/")] = true
	dirs[strings.TrimPrefix(libDir, "/")] = true
	for _, dir := range sortedByDepth(dirs) {
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: dir + "/", Mode: 0o755}); err != nil {
			return err
		}
	}
	err = eachGVisorFile(gvisor, func(name string, mode, size int64, body io.Reader) error {
		hdr := &tar.Header{Typeflag: tar.TypeReg, Name: strings.TrimPrefix(path.Join(path.Dir(runscPath), name), "/"), Mode: mode, Size: size}
		return copyEntry(tw, hdr, body)
	})
	if err != nil {
		return err
	}
	for _, f := range files {
		hdr := &tar.Header{Typeflag: tar.TypeReg, Name: strings.TrimPrefix(f.path, "/"), Mode: f.mode, Size: int64(len(f.data))}
		if err := copyEntry(tw, hdr, strings.NewReader(string(f.data))); err != nil {
			return err
		}
	}
	return tw.Close()
}

func copyEntry(tw *tar.Writer, hdr *tar.Header, body io.Reader) error {
	if err := tw.WriteHeader(hdr); err != nil {
		return fmt.Errorf("write %q: %w", hdr.Name, err)
	}
	if _, err := io.CopyN(tw, body, hdr.Size); err != nil && hdr.Typeflag == tar.TypeReg {
		return fmt.Errorf("write %q: %w", hdr.Name, err)
	}
	return nil
}

func eachEntry(r io.Reader, visit func(hdr *tar.Header, body io.Reader) error) error {
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := visit(hdr, tr); err != nil {
			return err
		}
	}
}

// eachGVisorFile visits the regular files of the release archive with their relative names.
func eachGVisorFile(archive io.Reader, visit func(name string, mode, size int64, body io.Reader) error) error {
	foundRunsc := false
	err := eachEntry(bzip2.NewReader(archive), func(hdr *tar.Header, body io.Reader) error {
		if hdr.Typeflag == tar.TypeDir {
			return nil
		}
		name := path.Clean(hdr.Name)
		if hdr.Typeflag != tar.TypeReg || !filepath.IsLocal(name) {
			return fmt.Errorf("unexpected entry %q", hdr.Name)
		}
		foundRunsc = foundRunsc || name == path.Base(runscPath)
		return visit(name, 0o755, hdr.Size, body)
	})
	if err != nil {
		return fmt.Errorf("read gVisor archive: %w", err)
	}
	if !foundRunsc {
		return errors.New("gVisor archive has no runsc")
	}
	return nil
}
