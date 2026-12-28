package linuxenv

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
)

// WithTestArtifacts replaces the pinned downloads with small ones served by transport.
func WithTestArtifacts(transport http.RoundTripper, ubuntu, gvisor []byte) Option {
	pin := func(name string, data []byte) artifact {
		sum := sha256.Sum256(data)
		return artifact{name: name, url: "https://example.test/" + name, digest: hex.EncodeToString(sum[:])}
	}
	return func(b *base) {
		b.fetch.client = &http.Client{Transport: transport}
		b.pins = pins{ubuntu: pin("ubuntu.tar.gz", ubuntu), gvisor: pin("gvisor.tar.bz2", gvisor)}
	}
}

// WithTestSentinel stands in for the binary that only `task build` embeds.
func WithTestSentinel(data string) Option {
	return func(b *base) { b.sentinel = []byte(data) }
}

// WithTestFreeSpace stands in for the space that is left on the disk.
func WithTestFreeSpace(bytes uint64) Option {
	return func(b *base) { b.free = func(string) (uint64, error) { return bytes, nil } }
}
