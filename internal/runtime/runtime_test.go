package runtime_test

import (
	"errors"
	"testing"

	"agentopo/internal/runtime"
)

func TestNewSessionID(t *testing.T) {
	t.Parallel()

	id1, err := runtime.NewSessionID()
	if err != nil {
		t.Fatalf("NewSessionID() error: %v", err)
	}
	id2, err := runtime.NewSessionID()
	if err != nil {
		t.Fatalf("NewSessionID() error: %v", err)
	}

	if len(id1) != 8 {
		t.Errorf("len(id1) = %d, want 8", len(id1))
	}
	if id1 == id2 {
		t.Errorf("expected unique session IDs, got identical %q", id1)
	}
}

func TestParseSessionID(t *testing.T) {
	t.Parallel()

	for _, in := range []string{"deadbeef", "agentopo-deadbeef", " deadbeef\n"} {
		if got, err := runtime.ParseSessionID(in); err != nil || got != "deadbeef" {
			t.Errorf("ParseSessionID(%q) = (%q, %v), want (deadbeef, nil)", in, got, err)
		}
	}

	for _, in := range []string{"", " ", ".", "..", "agentopo-", "agentopo-..", "../x", `a\b`, "a/b", "-rf"} {
		if got, err := runtime.ParseSessionID(in); !errors.Is(err, runtime.ErrInvalidSessionID) {
			t.Errorf("ParseSessionID(%q) = (%q, %v), want ErrInvalidSessionID", in, got, err)
		}
	}
}

func TestParseBytes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		in      string
		want    uint64
		wantErr bool
	}{
		{in: "0B", want: 0},
		{in: "512", want: 512},
		{in: "1KiB", want: 1024},
		{in: "1kB", want: 1000},
		{in: "64m", want: 64 * 1024 * 1024},
		{in: "4g", want: 4 * 1024 * 1024 * 1024},
		{in: "1.5GiB", want: uint64(1.5 * 1024 * 1024 * 1024)},
		{in: "", wantErr: true},
		{in: "-5m", wantErr: true},
		{in: "12xyz", wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.in, func(t *testing.T) {
			t.Parallel()
			got, err := runtime.ParseBytes(tc.in)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ParseBytes(%q) expected error, got %d", tc.in, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseBytes(%q) unexpected error: %v", tc.in, err)
			}
			if got != tc.want {
				t.Errorf("ParseBytes(%q) = %d, want %d", tc.in, got, tc.want)
			}
		})
	}
}
