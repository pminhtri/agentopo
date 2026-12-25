package catalog_test

import (
	"errors"
	"strings"
	"testing"
	"testing/fstest"

	"agentopo/internal/catalog"
)

type sample struct {
	Host string `yaml:"host"`
}

func (s sample) Check() error {
	if s.Host == "" {
		return errors.New("host is required")
	}
	return nil
}

func folder(files map[string]string) fstest.MapFS {
	fsys := fstest.MapFS{}
	for name, content := range files {
		fsys["things/"+name] = &fstest.MapFile{Data: []byte(content)}
	}
	return fsys
}

func TestLoadNamesEntriesAfterTheirFiles(t *testing.T) {
	t.Parallel()

	got, err := catalog.Load[sample](folder(map[string]string{"one.yaml": "host: a", "two-b.yaml": "host: b", ".hidden": "x", "sub/three.yaml": "host: c"}), "things")
	if err != nil || len(got) != 2 || got["one"].Host != "a" || got["two-b"].Host != "b" {
		t.Errorf("Load() = %+v, %v", got, err)
	}
	if names := catalog.Names(got); names != "one, two-b" {
		t.Errorf("Names() = %q", names)
	}
	if got, err := catalog.Load[sample](fstest.MapFS{}, "things"); err != nil || len(got) != 0 {
		t.Errorf("Load() without a folder = %+v, %v; want nothing", got, err)
	}
}

func TestLoadNamesTheFaultyFile(t *testing.T) {
	t.Parallel()

	for file, content := range map[string]string{
		"one.yml": "host: a", "One.yaml": "host: a", "a b.yaml": "host: a", "-one.yaml": "host: a", "notes.txt": "",
		"empty.yaml": "", "incomplete.yaml": "host: ''", "unknown.yaml": "host: a\nhots: b", "broken.yaml": "host: [", "large.yaml": "host: a\n#" + strings.Repeat("x", 2<<20),
	} {
		_, err := catalog.Load[sample](folder(map[string]string{"good.yaml": "host: a", file: content}), "things")
		if err == nil || !strings.Contains(err.Error(), file) {
			t.Errorf("Load() with %s error = %v, want one that names the file", file, err)
		}
	}
}
