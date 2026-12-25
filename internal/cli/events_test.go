package cli_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentopo/internal/audit"
)

func writeLog(t *testing.T, stateDir string) {
	t.Helper()
	log, err := audit.NewStore(stateDir).Create("deadbeef")
	if err != nil {
		t.Fatalf("create log: %v", err)
	}
	at := func(second int) time.Time { return time.Date(2026, 12, 24, 9, 0, second, 0, time.UTC) }
	access := func(second int, path, rule string) audit.Event {
		e := audit.Event{
			Time: at(second), LastTime: at(second), Kind: audit.KindFileAccess, Op: audit.OpRead, Outcome: audit.OutcomeOK,
			Zone: audit.ZoneWorkspace, Count: 3, Process: "cat", Sensitive: rule != "", Rule: rule,
		}
		e.SetPath(path)
		return e
	}
	unknown := audit.Event{Time: at(4), LastTime: at(4), Kind: audit.KindFileAccess, Op: audit.OpDelete, Outcome: audit.OutcomeOK, Count: 1, PathUnknown: true}
	connect := func(host string, outcome audit.Outcome) audit.Event {
		return audit.Event{Time: at(4), LastTime: at(4), Kind: audit.KindNetConnect, Host: host, Port: "443", Outcome: outcome, Count: 1}
	}
	for _, e := range []audit.Event{
		{Time: at(0), Kind: audit.KindSessionStart, Agent: "example-agent", Coverage: audit.CoverageFull},
		access(3, "/workspace/late", ""),
		access(1, "/workspace/.env", "**/.env"),
		access(2, "/workspace/\x1b[2Jdisguised\n", ""),
		unknown,
		connect("api.example.test", audit.OutcomeOK),
		connect("hostile.test", audit.OutcomeDenied),
		{Time: at(5), Kind: audit.KindGap, Lost: 9, Reason: audit.GapBufferFull},
	} {
		if err := log.Append(e); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	if err := log.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

func TestEvents(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	writeLog(t, stateDir)
	res := executeIn(t, stateDir, &fakeRuntime{}, "events", "agentopo-deadbeef")
	if res.err != nil {
		t.Fatalf("events: %v", res.err)
	}
	last := -1
	for _, want := range []string{
		"session start", "/workspace/.env x3  [sensitive: **/.env]", `/workspace/\x1b[2Jdisguised\n`, "/workspace/late", "(path not reported)", "9 records",
	} {
		i := strings.Index(res.stdout, want)
		if i <= last {
			t.Errorf("%q is missing or out of order in:\n%s", want, res.stdout)
		}
		last = i
	}
	if strings.ContainsRune(res.stdout, '\x1b') {
		t.Error("a file name can control the terminal")
	}
}

func TestEventsSensitiveOnly(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	writeLog(t, stateDir)
	res := executeIn(t, stateDir, &fakeRuntime{}, "events", "deadbeef", "--sensitive")
	if res.err != nil || !strings.Contains(res.stdout, ".env") || !strings.Contains(res.stdout, "MISSING") || strings.Contains(res.stdout, "late") {
		t.Errorf("events --sensitive = %v:\n%s", res.err, res.stdout)
	}
}

func TestEventsNetworkOnly(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	writeLog(t, stateDir)
	res := executeIn(t, stateDir, &fakeRuntime{}, "events", "deadbeef", "--network")
	if res.err != nil {
		t.Fatalf("events --network: %v", res.err)
	}
	for _, want := range []string{"api.example.test:443", "hostile.test:443", "denied", "MISSING", "9 records"} {
		if !strings.Contains(res.stdout, want) {
			t.Errorf("%q is missing in:\n%s", want, res.stdout)
		}
	}
	for _, unwanted := range []string{"session start", ".env", "late", "(path not reported)"} {
		if strings.Contains(res.stdout, unwanted) {
			t.Errorf("%q is not a network connection:\n%s", unwanted, res.stdout)
		}
	}
}

func TestEventsRejectsCombinedFilters(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	writeLog(t, stateDir)
	res := executeIn(t, stateDir, &fakeRuntime{}, "events", "deadbeef", "--network", "--sensitive")
	if res.err == nil || res.stdout != "" {
		t.Errorf("events --network --sensitive = %v, want an error and no events:\n%s", res.err, res.stdout)
	}
}

func TestEventsWithDamagedOrMissingLog(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	writeLog(t, stateDir)
	path := filepath.Join(stateDir, "audit", "deadbeef", "events.jsonl")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	if err := os.WriteFile(path, data[:len(data)-10], 0o600); err != nil {
		t.Fatalf("write log: %v", err)
	}
	res := executeIn(t, stateDir, &fakeRuntime{}, "events", "deadbeef")
	if res.err != nil || !strings.Contains(res.stdout, "late") || !strings.Contains(res.stderr, "ends in the middle") {
		t.Errorf("damaged log: %v\n%s\n%s", res.err, res.stdout, res.stderr)
	}

	for _, id := range []string{"cafebabe", "..", ""} {
		if res := executeIn(t, stateDir, &fakeRuntime{}, "events", id); res.err == nil {
			t.Errorf("events %q = nil, want error", id)
		}
	}
}
