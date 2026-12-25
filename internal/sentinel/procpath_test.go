package sentinel_test

import (
	"slices"
	"strings"
	"testing"

	"agentopo/internal/audit"
)

// eventFor returns what is reported for the last of several calls.
func eventFor(t *testing.T, messages ...[]byte) audit.Event {
	t.Helper()
	h := startServer(t)
	stream := h.open(t, testRequest())
	h.sandbox(t, messages...)
	events := stream.events(t)
	return events[len(events)-1]
}

// Agents that save files safely open the folder first, and then name the file through /proc/self/fd.
func TestPathsThroughProcAreFollowed(t *testing.T) {
	t.Parallel()

	folder := openCall{path: "/workspace", result: 18}.message()
	tests := []struct {
		name     string
		messages [][]byte
		want     audit.Event
	}{
		{"file below an open folder", [][]byte{folder, openCall{path: "/proc/self/fd/18/notes.txt", flags: 1}.message()}, audit.Event{Path: "/workspace/notes.txt", Zone: audit.ZoneWorkspace}},
		{"thread and own number", [][]byte{folder, openCall{path: "/proc/1/task/7/fd/18/.env"}.message()}, audit.Event{Path: "/workspace/.env", Zone: audit.ZoneWorkspace, Rule: "**/.env"}},
		{"short form", [][]byte{folder, openCall{path: "/dev/fd/18/.env"}.message()}, audit.Event{Path: "/workspace/.env", Zone: audit.ZoneWorkspace, Rule: "**/.env"}},
		{"folder opened through another link", [][]byte{
			folder, openCall{path: "/proc/self/fd/18/sub", result: 19}.message(), openCall{path: "/proc/self/fd/19/a", flags: 1}.message(),
		}, audit.Event{Path: "/workspace/sub/a", Zone: audit.ZoneWorkspace}},
		{"root", [][]byte{openCall{path: "/proc/self/root/workspace/.env"}.message()}, audit.Event{Path: "/workspace/.env", Zone: audit.ZoneWorkspace, Rule: "**/.env"}},
		{"working directory", [][]byte{openCall{path: "/proc/self/cwd/.env", cwd: "/workspace"}.message()}, audit.Event{Path: "/workspace/.env", Zone: audit.ZoneWorkspace, Rule: "**/.env"}},
		{"parent of the target", [][]byte{openCall{path: "/proc/self/cwd/../.env", cwd: "/workspace/sub"}.message()}, audit.Event{Path: "/workspace/.env", Zone: audit.ZoneWorkspace, Rule: "**/.env"}},
		{"nested links", [][]byte{openCall{path: "/proc//self/root/proc/thread-self/./root/workspace/.env"}.message()}, audit.Event{Path: "/workspace/.env", Zone: audit.ZoneWorkspace, Rule: "**/.env"}},
		{"relative to proc", [][]byte{openCall{path: "root/workspace/.env", cwd: "/proc/self"}.message()}, audit.Event{Path: "/workspace/.env", Zone: audit.ZoneWorkspace, Rule: "**/.env"}},

		{"unknown descriptor", [][]byte{openCall{path: "/proc/self/fd/18/a", flags: 1}.message()}, audit.Event{Path: "/proc/self/fd/18/a", Zone: audit.ZoneUnknown}},
		{"unknown descriptor with secret", [][]byte{openCall{path: "/proc/self/fd/18/.env"}.message()}, audit.Event{Path: "/proc/self/fd/18/.env", Zone: audit.ZoneUnknown, Rule: "**/.env"}},
		{"descriptor of another process", [][]byte{folder, openCall{path: "/proc/self/fd/18/a", pid: 2}.message()}, audit.Event{Path: "/proc/self/fd/18/a", Zone: audit.ZoneUnknown}},
		{"failed open", [][]byte{openCall{path: "/workspace", errno: 13, result: 18}.message(), openCall{path: "/proc/self/fd/18/a"}.message()}, audit.Event{Path: "/proc/self/fd/18/a", Zone: audit.ZoneUnknown}},
		{"process ended", [][]byte{
			openCall{path: "/workspace", pid: 2, result: 18}.message(), taskExit(2, 2), openCall{path: "/proc/self/fd/18/a", pid: 2}.message(),
		}, audit.Event{Path: "/proc/self/fd/18/a", Zone: audit.ZoneUnknown}},
		{"number reused by a call without path", [][]byte{folder, rawResult(437, 18), openCall{path: "/proc/self/fd/18/a"}.message()}, audit.Event{Path: "/proc/self/fd/18/a", Zone: audit.ZoneUnknown}},
		{"ordinary proc file", [][]byte{openCall{path: "/proc/self/oom_score_adj", flags: 1}.message()}, audit.Event{Path: "/proc/self/oom_score_adj", Zone: audit.ZoneSystem}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := eventFor(t, tc.messages...)
			if got.Path != tc.want.Path || got.Zone != tc.want.Zone || got.Rule != tc.want.Rule || got.Sensitive != (tc.want.Rule != "") {
				t.Errorf("event = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestManyDescriptorsStayBounded(t *testing.T) {
	t.Parallel()

	h := startServer(t)
	stream := h.open(t, testRequest())
	var messages [][]byte
	for i := range uint64(40_000) {
		messages = append(messages, openCall{path: "/workspace/a", result: i + 1}.message())
	}
	messages = append(messages, openCall{path: "/workspace", result: 3}.message(), openCall{path: "/proc/self/fd/3/last"}.message(),
		openCall{path: "/proc/self" + strings.Repeat("/x", 30_000)}.message())
	h.sandbox(t, messages...)
	if events := stream.events(t); !slices.ContainsFunc(events, func(e audit.Event) bool { return e.Path == "/workspace/last" }) {
		t.Error("the newest descriptor was forgotten")
	}
}
