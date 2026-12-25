package textdiff_test

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

	"agentopo/internal/textdiff"
)

func render(hunks []textdiff.Hunk) string {
	var out strings.Builder
	for _, h := range hunks {
		out.WriteString(h.Header() + "\n")
		for _, line := range h.Lines {
			out.WriteString(string(line.Kind) + line.Text)
			if line.NoBreak {
				out.WriteString("<no break>")
			}
			out.WriteString("\n")
		}
	}
	return out.String()
}

func numbered(from, to int) string {
	var out strings.Builder
	for i := from; i <= to; i++ {
		fmt.Fprintln(&out, i)
	}
	return out.String()
}

func TestCompare(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name, before, after, want string
	}{
		{"equal", "a\nb\n", "a\nb\n", ""},
		{"created", "", "a\nb\n", "@@ -0,0 +1,2 @@\n+a\n+b\n"},
		{"deleted", "a\n", "", "@@ -1 +0,0 @@\n-a\n"},
		{"changed", "a\nb\nc\n", "a\nx\nc\n", "@@ -1,3 +1,3 @@\n a\n-b\n+x\n c\n"},
		{"line break added", "a", "a\n", "@@ -1 +1 @@\n-a<no break>\n+a\n"},
		{"far apart", numbered(1, 20), strings.Replace(strings.Replace(numbered(1, 20), "2\n", "two\n", 1), "19\n", "x\n", 1), "@@ -1,5 +1,5 @@\n 1\n-2\n+two\n 3\n 4\n 5\n@@ -16,5 +16,5 @@\n 16\n 17\n 18\n-19\n+x\n 20\n"},
		{"close together", numbered(1, 9), strings.Replace(strings.Replace(numbered(1, 9), "2\n", "x\n", 1), "8\n", "y\n", 1), "@@ -1,9 +1,9 @@\n 1\n-2\n+x\n 3\n 4\n 5\n 6\n 7\n-8\n+y\n 9\n"},
	}
	for _, tc := range tests {
		if got := render(textdiff.Compare(tc.before, tc.after)); got != tc.want {
			t.Errorf("%s:\n%s\nwant:\n%s", tc.name, got, tc.want)
		}
	}
}

// apply plays the patch tool, so any wrong position or missing line shows.
func apply(t *testing.T, before string, hunks []textdiff.Hunk) string {
	t.Helper()
	lines := strings.SplitAfter(before, "\n")
	var out strings.Builder
	next := 0
	for _, h := range hunks {
		start := h.OldStart - 1
		if start < next {
			t.Fatalf("hunk %s overlaps the one before", h.Header())
		}
		for ; next < start; next++ {
			out.WriteString(lines[next])
		}
		for _, line := range h.Lines {
			text := line.Text
			if !line.NoBreak {
				text += "\n"
			}
			if line.Kind != textdiff.Added {
				if lines[next] != text {
					t.Fatalf("hunk %s expects %q in line %d, which is %q", h.Header(), text, next+1, lines[next])
				}
				next++
			}
			if line.Kind != textdiff.Removed {
				out.WriteString(text)
			}
		}
	}
	return out.String() + strings.Join(lines[next:], "")
}

func TestCompareAlwaysLeadsToTheNewText(t *testing.T) {
	t.Parallel()

	random := rand.New(rand.NewPCG(1, 2))
	text := func(lines, words int) string {
		var out strings.Builder
		for range random.IntN(lines + 1) {
			fmt.Fprintf(&out, "%d\n", random.IntN(words))
		}
		if random.IntN(3) == 0 {
			out.WriteString("end")
		}
		return out.String()
	}
	for range 3000 {
		before, after := text(30, 6), text(30, 6)
		if got := apply(t, before, textdiff.Compare(before, after)); got != after {
			t.Fatalf("%q to %q gives %q", before, after, got)
		}
	}
	// These differ too much for a shortest comparison.
	before, after := text(1, 1)+numbered(1, 5000), numbered(5001, 10_000)
	if got := apply(t, before, textdiff.Compare(before, after)); got != after {
		t.Error("two very different texts do not lead to the new one")
	}
}
