package audit_test

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"agentopo/internal/audit"
)

const (
	accessLine = `{"v":1,"src_seq":1,"time":"2026-12-24T09:00:00Z","kind":"file.access","op":"read","path":"/workspace/a","zone":"workspace","outcome":"ok","count":1,"last_time":"2026-12-24T09:00:00Z"}`
	unknown    = `{"v":1,"src_seq":1,"time":"2026-12-24T09:00:00Z","kind":"file.access","op":"delete","path_unknown":true,"outcome":"ok","count":1,"last_time":"2026-12-24T09:00:00Z"}`
)

func at(second int) time.Time { return time.Date(2026, 12, 24, 9, 0, second, 0, time.UTC) }

func access(srcSeq uint64, path string) audit.Event {
	e := audit.Event{
		SrcSeq: srcSeq, Time: at(0), Kind: audit.KindFileAccess, Op: audit.OpRead,
		Outcome: audit.OutcomeOK, Zone: audit.ZoneWorkspace, Count: 1, LastTime: at(0),
	}
	e.SetPath(path)
	return e
}

func TestSourceDecoderRejectsInvalidInput(t *testing.T) {
	t.Parallel()

	replace := func(old, replacement string) string { return strings.Replace(accessLine, old, replacement, 1) }
	tests := []struct {
		name string
		line string
		ok   bool
	}{
		{name: "access", line: accessLine, ok: true},
		{name: "unknown path is explicit", line: unknown, ok: true},
		{name: "path silently missing", line: replace(`"path":"/workspace/a",`, "")},
		{name: "unknown path with a value", line: replace(`"path":`, `"path_unknown":true,"path":`)},
		{name: "unknown path with a zone", line: strings.Replace(unknown, `"outcome"`, `"zone":"home","outcome"`, 1)},
		{name: "unknown field", line: replace(`"op"`, `"extra":1,"op"`)},
		{name: "unknown kind", line: replace("file.access", "file.magic")},
		{name: "host kind", line: `{"v":1,"src_seq":1,"time":"2026-12-24T09:00:00Z","kind":"session.end","result":"success"}`},
		{name: "forged session", line: replace(`"src_seq"`, `"session":"deadbeef","src_seq"`)},
		{name: "forged seq", line: replace(`"src_seq"`, `"seq":9,"src_seq"`)},
		{name: "field of another kind", line: replace(`"op"`, `"lost":5,"op"`)},
		{name: "newer version", line: replace(`"v":1`, `"v":2`)},
		{name: "sensitive without rule", line: replace(`"count"`, `"sensitive":true,"count"`)},
		{name: "unknown op", line: replace(`"read"`, `"stat"`)},
		{name: "no time", line: replace(`"time":"2026-12-24T09:00:00Z",`, "")},
		{name: "two values", line: accessLine + accessLine},
		{name: "not json", line: "plain text"},
		{name: "text too long", line: replace("/workspace/a", "/"+strings.Repeat("a", audit.MaxText))},
		{name: "line too long", line: replace("/workspace/a", "/"+strings.Repeat("a", audit.MaxLine))},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := audit.NewSourceDecoder(strings.NewReader(tc.line + "\n")).Next()
			if tc.ok && err != nil {
				t.Fatalf("Next() error = %v, want none", err)
			}
			if !tc.ok && !errors.Is(err, audit.ErrMalformed) {
				t.Fatalf("Next() error = %v, want ErrMalformed", err)
			}
		})
	}
}

func TestDecoderReportsPartialLastLine(t *testing.T) {
	t.Parallel()

	dec := audit.NewSourceDecoder(strings.NewReader(accessLine + "\n" + accessLine[:20]))
	if _, err := dec.Next(); err != nil {
		t.Fatalf("Next() error: %v", err)
	}
	if _, err := dec.Next(); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("Next() error = %v, want ErrUnexpectedEOF", err)
	}
}

func TestSetPathKeepsHostileNames(t *testing.T) {
	t.Parallel()

	for _, raw := range []string{"/a/b", "/a/\n\x1b[31m", "/bad/\xff\xfe", "/" + strings.Repeat("\xffa", 2047)} {
		line, err := audit.EncodeSource(access(1, raw))
		if err != nil {
			t.Fatalf("EncodeSource(%.20q) error: %v", raw, err)
		}
		if bytes.Count(line, []byte("\n")) != 1 {
			t.Errorf("path %.20q broke the line format", raw)
		}
		e, err := audit.NewSourceDecoder(bytes.NewReader(line)).Next()
		if err != nil {
			t.Fatalf("Next() error: %v", err)
		}
		if got := e.Path; got != raw && string(e.PathRaw) != raw {
			t.Errorf("path %.20q came back as %.20q (raw %.20q)", raw, got, e.PathRaw)
		}
	}

	for _, raw := range []string{"", strings.Repeat("a", audit.MaxText)} {
		var e audit.Event
		e.SetPath(raw)
		if !e.PathUnknown || e.Path != "" {
			t.Errorf("SetPath with %d bytes = %+v, want unknown", len(raw), e)
		}
	}
}

func readAll(t *testing.T, store *audit.Store, session string) []audit.Event {
	t.Helper()
	f, err := store.Open(session)
	if err != nil {
		t.Fatalf("Open() error: %v", err)
	}
	defer func() { _ = f.Close() }()

	var events []audit.Event
	dec := audit.NewDecoder(f)
	for {
		e, err := dec.Next()
		if errors.Is(err, io.EOF) {
			return events
		}
		if err != nil {
			t.Fatalf("Next() error: %v", err)
		}
		events = append(events, e)
	}
}

func newWriter(t *testing.T, store *audit.Store) *audit.Writer {
	t.Helper()
	w, err := store.Create("deadbeef")
	if err != nil {
		t.Fatalf("Create() error: %v", err)
	}
	return w
}

func TestWriterNumbersEventsAndReportsMissingOnes(t *testing.T) {
	t.Parallel()

	store := audit.NewStore(t.TempDir())
	w := newWriter(t, store)
	gap := audit.Event{SrcSeq: 9, Time: at(1), Kind: audit.KindGap, Lost: 3, Reason: audit.GapBufferFull}
	for _, e := range []audit.Event{
		{Time: at(0), Kind: audit.KindSessionStart, Agent: "example-agent", Coverage: audit.CoverageFull},
		access(1, "/workspace/a"), access(2, "/workspace/b"), access(6, "/workspace/c"), gap, access(10, "/workspace/d"),
	} {
		if err := w.Append(e); err != nil {
			t.Fatalf("Append(%+v) error: %v", e, err)
		}
	}
	if err := w.Append(access(10, "/workspace/again")); !errors.Is(err, audit.ErrMalformed) {
		t.Errorf("Append(repeated src_seq) error = %v, want ErrMalformed", err)
	}
	if got := w.LastSourceSeq(); got != 10 {
		t.Errorf("LastSourceSeq() = %d, want 10", got)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close() error: %v", err)
	}

	var gaps []uint64
	for i, e := range readAll(t, store, "deadbeef") {
		if e.Seq != uint64(i+1) || e.Session != "deadbeef" {
			t.Errorf("event %d has seq %d and session %q", i, e.Seq, e.Session)
		}
		if e.Kind == audit.KindGap {
			gaps = append(gaps, e.Lost)
		}
	}
	// 3-5 went missing without notice; 7-9 were reported by the source and must not be counted twice.
	if want := []uint64{3, 3}; !reflect.DeepEqual(gaps, want) {
		t.Errorf("gaps = %v, want %v", gaps, want)
	}
}

func TestWriterSizeLimitIsReported(t *testing.T) {
	t.Parallel()

	store := audit.NewStore(t.TempDir(), audit.WithMaxBytes(1000))
	w := newWriter(t, store)
	for i := range uint64(50) {
		if err := w.Append(access(i+1, "/workspace/a")); err != nil {
			t.Fatalf("Append() error: %v", err)
		}
	}
	if err := w.Append(audit.Event{Time: at(2), Kind: audit.KindSessionEnd, Result: audit.ResultSuccess}); err != nil {
		t.Fatalf("Append(end) error: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close() error: %v", err)
	}

	events := readAll(t, store, "deadbeef")
	last, gap := events[len(events)-1], events[len(events)-2]
	if last.Kind != audit.KindSessionEnd || gap.Reason != audit.GapSizeLimit {
		t.Fatalf("log ends with %q, %q; want a size gap and the session end", gap.Reason, last.Kind)
	}
	if kept := uint64(len(events) - 2); kept+gap.Lost != 50 {
		t.Errorf("kept %d and lost %d, want 50 together", kept, gap.Lost)
	}
}

func TestReopenContinuesALog(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		tail    string
		ended   bool
		wantGap bool
	}{
		"ended":             {ended: true},
		"interrupted":       {wantGap: true},
		"cut within a line": {tail: `{"v":1,"seq":3,"ki`, wantGap: true},
		"cut after the end": {tail: `{"v":1`, ended: true},
	} {
		dir := t.TempDir()
		store := audit.NewStore(dir)
		w := newWriter(t, store)
		events := []audit.Event{access(1, "/workspace/a"), access(2, "/workspace/b")}
		if tc.ended {
			events = append(events, audit.Event{Time: at(9), Kind: audit.KindSessionEnd, Result: audit.ResultSuccess})
		}
		for _, e := range events {
			if err := w.Append(e); err != nil {
				t.Fatalf("%s: append: %v", name, err)
			}
		}
		if err := w.Close(); err != nil {
			t.Fatalf("%s: close: %v", name, err)
		}
		files, err := filepath.Glob(filepath.Join(dir, "audit", "*", "events.jsonl"))
		if err != nil || len(files) != 1 {
			t.Fatalf("%s: logs = %q, %v", name, files, err)
		}
		data, err := os.ReadFile(files[0])
		if err != nil {
			t.Fatalf("%s: read: %v", name, err)
		}
		if err := os.WriteFile(files[0], append(data, tc.tail...), 0o600); err != nil {
			t.Fatalf("%s: write: %v", name, err)
		}

		session := filepath.Base(filepath.Dir(files[0]))
		w, err = store.Reopen(session)
		if err != nil {
			t.Fatalf("%s: Reopen() error: %v", name, err)
		}
		// Another container starts counting from one again.
		if err := errors.Join(w.Append(access(1, "/workspace/c")), w.Close()); err != nil {
			t.Fatalf("%s: append: %v", name, err)
		}
		got := readAll(t, store, session)
		want := len(events) + 1
		if tc.wantGap {
			want++
			if gap := got[len(events)]; gap.Reason != audit.GapMonitorLost {
				t.Errorf("%s: event = %+v, want a gap", name, gap)
			}
		}
		if len(got) != want || got[len(got)-1].Path != "/workspace/c" {
			t.Errorf("%s: %d events, want %d: %+v", name, len(got), want, got)
		}
		for i, e := range got {
			if e.Seq != uint64(i+1) {
				t.Errorf("%s: event %d has number %d", name, i+1, e.Seq)
			}
		}
	}
	if _, err := audit.NewStore(t.TempDir()).Reopen(".."); err == nil {
		t.Error("Reopen(..) = nil, want an error")
	}
}

func TestStoreStaysInsideItsDirectory(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	keep := filepath.Join(stateDir, "keep")
	if err := os.WriteFile(keep, nil, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	store := audit.NewStore(stateDir)
	if err := store.Delete("deadbeef"); err != nil {
		t.Errorf("Delete(missing) error: %v", err)
	}
	if err := newWriter(t, store).Close(); err != nil {
		t.Fatalf("Close() error: %v", err)
	}
	if _, err := store.Create("deadbeef"); !errors.Is(err, fs.ErrExist) {
		t.Errorf("Create(existing) error = %v, want ErrExist", err)
	}

	for _, id := range []string{"", ".", "..", "../keep", "a/b", filepath.Join("..", "audit")} {
		if err := store.Delete(id); err == nil {
			t.Errorf("Delete(%q) = nil, want error", id)
		}
		if _, err := store.Create(id); err == nil {
			t.Errorf("Create(%q) = nil, want error", id)
		}
		if _, err := store.Open(id); err == nil {
			t.Errorf("Open(%q) = nil, want error", id)
		}
	}
	if _, err := os.Stat(keep); err != nil {
		t.Errorf("file outside the store is gone: %v", err)
	}

	if err := store.Delete("deadbeef"); err != nil {
		t.Fatalf("Delete() error: %v", err)
	}
	if _, err := store.Open("deadbeef"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Open(deleted) error = %v, want ErrNotExist", err)
	}
}

func FuzzSourceDecoder(f *testing.F) {
	f.Add([]byte(accessLine + "\n"))
	f.Add([]byte(unknown + "\n"))
	f.Add([]byte(`{"v":1,"src_seq":2,"time":"2026-12-24T09:00:00Z","kind":"audit.gap","lost":1,"reason":"buffer_full"}` + "\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		e, err := audit.NewSourceDecoder(bytes.NewReader(data)).Next()
		if err != nil {
			return
		}
		line, err := audit.EncodeSource(e)
		if err != nil {
			t.Fatalf("accepted event does not encode: %v", err)
		}
		again, err := audit.NewSourceDecoder(bytes.NewReader(line)).Next()
		if err != nil || !reflect.DeepEqual(again, e) {
			t.Fatalf("round trip changed the event:\n%+v\n%+v\n%v", e, again, err)
		}
	})
}
