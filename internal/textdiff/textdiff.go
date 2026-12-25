// Package textdiff compares two texts line by line.
package textdiff

import (
	"fmt"
	"slices"
	"strings"
)

const (
	contextLines = 3
	// maxEdits bounds time and memory. Texts that differ more are shown as replaced, which is still correct.
	maxEdits = 1000
)

// Kind tells which text a line belongs to.
type Kind byte

const (
	Same    Kind = ' '
	Removed Kind = '-'
	Added   Kind = '+'
)

// Line is one line of a hunk without its line break.
type Line struct {
	Kind Kind
	Text string
	// NoBreak is set for a last line that does not end with a line break.
	NoBreak bool
}

// Hunk is a group of differences that lie close together.
type Hunk struct {
	OldStart, OldCount int
	NewStart, NewCount int
	Lines              []Line
}

// Header returns the position of the hunk in the usual form.
func (h Hunk) Header() string {
	return fmt.Sprintf("@@ -%s +%s @@", span(h.OldStart, h.OldCount), span(h.NewStart, h.NewCount))
}

func span(start, count int) string {
	if count == 0 {
		start--
	}
	if count == 1 {
		return fmt.Sprint(start)
	}
	return fmt.Sprintf("%d,%d", start, count)
}

// Compare returns the differences between two texts, or nothing when they are equal.
func Compare(before, after string) []Hunk {
	return hunks(edits(split(before), split(after)))
}

func split(text string) []string {
	lines := strings.SplitAfter(text, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

type edit struct {
	kind Kind
	text string
}

func edits(a, b []string) []edit {
	head := 0
	for head < len(a) && head < len(b) && a[head] == b[head] {
		head++
	}
	tail := 0
	for tail < len(a)-head && tail < len(b)-head && a[len(a)-1-tail] == b[len(b)-1-tail] {
		tail++
	}
	var out []edit
	for _, line := range a[:head] {
		out = append(out, edit{Same, line})
	}
	out = append(out, shortest(a[head:len(a)-tail], b[head:len(b)-tail])...)
	for _, line := range a[len(a)-tail:] {
		out = append(out, edit{Same, line})
	}
	return out
}

// shortest follows Myers' algorithm: for each number of edits, it finds how far each diagonal gets.
func shortest(a, b []string) []edit {
	limit := min(len(a)+len(b), maxEdits)
	offset := limit + 1
	reach := make([]int, 2*limit+3)
	var history [][]int
	for d := 0; d <= limit; d++ {
		history = append(history, append([]int(nil), reach[offset-d-1:offset+d+2]...))
		for k := -d; k <= d; k += 2 {
			var x int
			if k == -d || (k != d && reach[offset+k-1] < reach[offset+k+1]) {
				x = reach[offset+k+1]
			} else {
				x = reach[offset+k-1] + 1
			}
			for x < len(a) && x-k < len(b) && a[x] == b[x-k] {
				x++
			}
			reach[offset+k] = x
			if x >= len(a) && x-k >= len(b) {
				return retrace(a, b, history)
			}
		}
	}
	return replaced(a, b)
}

func retrace(a, b []string, history [][]int) []edit {
	var reversed []edit
	x, y := len(a), len(b)
	for d, saved := range slices.Backward(history) {
		// Each entry holds the diagonals -d-1 to d+1.
		reach := func(k int) int { return saved[k+d+1] }
		k := x - y
		previous := k - 1
		if k == -d || (k != d && reach(k-1) < reach(k+1)) {
			previous = k + 1
		}
		startX := reach(previous)
		startY := startX - previous
		for x > max(startX, 0) && y > max(startY, 0) && a[x-1] == b[y-1] {
			x, y = x-1, y-1
			reversed = append(reversed, edit{Same, a[x]})
		}
		if d == 0 {
			break
		}
		if previous == k+1 {
			y--
			reversed = append(reversed, edit{Added, b[y]})
		} else {
			x--
			reversed = append(reversed, edit{Removed, a[x]})
		}
	}
	slices.Reverse(reversed)
	return reversed
}

func replaced(a, b []string) []edit {
	out := make([]edit, 0, len(a)+len(b))
	for _, line := range a {
		out = append(out, edit{Removed, line})
	}
	for _, line := range b {
		out = append(out, edit{Added, line})
	}
	return out
}

func hunks(all []edit) []Hunk {
	var out []Hunk
	oldLine, newLine := 1, 1
	// shown is the end of the last hunk, including the lines that follow its last difference.
	shown := 0
	for i, e := range all {
		if e.kind != Same {
			if start := max(i-contextLines, 0); len(out) == 0 || start > shown {
				before := i - start
				out = append(out, Hunk{OldStart: oldLine - before, NewStart: newLine - before})
				for _, line := range all[start:i] {
					out[len(out)-1].add(line)
				}
			} else if i > shown {
				for _, line := range all[shown:i] {
					out[len(out)-1].add(line)
				}
			}
			shown = i + 1 + contextLines
		}
		if i < shown {
			out[len(out)-1].add(e)
		}
		if e.kind != Added {
			oldLine++
		}
		if e.kind != Removed {
			newLine++
		}
	}
	return out
}

func (h *Hunk) add(e edit) {
	text, broken := strings.CutSuffix(e.text, "\n")
	h.Lines = append(h.Lines, Line{Kind: e.kind, Text: text, NoBreak: !broken})
	if e.kind != Added {
		h.OldCount++
	}
	if e.kind != Removed {
		h.NewCount++
	}
}
