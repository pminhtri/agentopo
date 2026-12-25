package linuxenv

import (
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
)

const (
	gvisorRelease = "20261221"
	ubuntuRelease = "24.04.5"
	// aptSnapshot freezes every package version that apt installs.
	aptSnapshot = "20261220T000000Z"

	maxDownload = 512 << 20
)

// artifact is a pinned download. SHA-256 and SHA-512 digests are told apart by length.
type artifact struct {
	name   string
	url    string
	digest string
}

type pins struct {
	ubuntu artifact
	gvisor artifact
}

func pinsFor(arch string) (pins, error) {
	switch arch {
	case "amd64":
		return pins{
			ubuntu: ubuntuBase(arch, "e77b6f10c2590cef872b33ee9f635a0e3fd1f57fb074c0e52b5c7f56147a0c86"),
			gvisor: gvisorArchive("x86_64", "65c0f20ad32e048f78b9cd93f9802a2fb6d6ba22cc1e2cd9036efd5b091c2605775bcb8d666ec7157335969bd829e7e4b8509f51ab0cb53ef2265becf8f92f2c"),
		}, nil
	case "arm64":
		return pins{
			ubuntu: ubuntuBase(arch, "a91d5a93010193712d346d761372b7c9db6dfcf093893161c64ca107f05914f2"),
			gvisor: gvisorArchive("aarch64", "f8c2cb8dfd305162577ea301d88d0b3d8f393eb19ea9e6f849b4bf6a43fd9c101e2ea6e47f5cbb857c9f6550c905fe5c11d815cd14ce7ce88a59327e2e8ea9a6"),
		}, nil
	default:
		return pins{}, fmt.Errorf("unsupported architecture %q", arch)
	}
}

func ubuntuBase(arch, digest string) artifact {
	name := fmt.Sprintf("ubuntu-base-%s-base-%s.tar.gz", ubuntuRelease, arch)
	return artifact{name: name, url: "https://cdimage.ubuntu.com/ubuntu-base/releases/24.04/release/" + name, digest: digest}
}

func gvisorArchive(machine, digest string) artifact {
	return artifact{
		name:   fmt.Sprintf("gvisor-%s-%s.tar.bz2", gvisorRelease, machine),
		url:    fmt.Sprintf("https://storage.googleapis.com/gvisor/releases/release/%s/%s/gvisor.tar.bz2", gvisorRelease, machine),
		digest: digest,
	}
}

func (a artifact) newHash() hash.Hash {
	if len(a.digest) == hex.EncodedLen(sha512.Size) {
		return sha512.New()
	}
	return sha256.New()
}

// fetcher downloads artifacts into a cache directory and never returns one with a wrong digest.
type fetcher struct {
	client *http.Client
	dir    string
}

func (f fetcher) get(ctx context.Context, a artifact) (string, error) {
	target := filepath.Join(f.dir, a.name)
	switch err := verifyFile(target, a); {
	case err == nil:
		return target, nil
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, errDigest):
	default:
		return "", err
	}
	if err := os.MkdirAll(f.dir, 0o750); err != nil {
		return "", fmt.Errorf("create download dir: %w", err)
	}
	if err := f.download(ctx, a, target); err != nil {
		return "", fmt.Errorf("download %s: %w", a.url, err)
	}
	return target, nil
}

func (f fetcher) download(ctx context.Context, a artifact, target string) (err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.url, http.NoBody)
	if err != nil {
		return err
	}
	resp, err := f.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status %s", resp.Status)
	}

	tmp, err := os.CreateTemp(f.dir, a.name+".*.part")
	if err != nil {
		return fmt.Errorf("create temporary file: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}
	}()

	sum := a.newHash()
	if _, err := io.Copy(io.MultiWriter(tmp, sum), io.LimitReader(resp.Body, maxDownload)); err != nil {
		return err
	}
	if err := checkDigest(a, sum); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), target)
}

var errDigest = errors.New("checksum does not match")

func verifyFile(path string, a artifact) error {
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	sum := a.newHash()
	if _, err := io.Copy(sum, f); err != nil {
		return fmt.Errorf("read %q: %w", path, err)
	}
	return checkDigest(a, sum)
}

func checkDigest(a artifact, sum hash.Hash) error {
	if got := hex.EncodeToString(sum.Sum(nil)); got != a.digest {
		return fmt.Errorf("%w for %s: got %s, want %s", errDigest, a.name, got, a.digest)
	}
	return nil
}
