// Package pathrule matches relative paths against rules such as "**/.env".
// It ignores letter case, because on many systems ".ENV" and ".env" are the same file.
package pathrule

import (
	"fmt"
	"path"
	"slices"
	"strings"
)

const anyDepth = "**"

// Rules is a compiled list of path patterns.
type Rules struct {
	rules []rule
}

type rule struct {
	text     string
	segments []string
}

// Compile parses patterns, where "**" stands for any number of directories.
func Compile(patterns []string) (Rules, error) {
	rules := make([]rule, 0, len(patterns))
	for _, text := range patterns {
		segments := strings.Split(strings.ToLower(text), "/")
		for _, segment := range segments {
			if segment == "" || segment == "." || segment == ".." || strings.Contains(segment, `\`) {
				return Rules{}, fmt.Errorf("invalid path pattern %q (use a relative path with forward slashes)", text)
			}
			if segment != anyDepth && strings.Contains(segment, anyDepth) {
				return Rules{}, fmt.Errorf("invalid path pattern %q (** must stand alone between slashes)", text)
			}
			if _, err := path.Match(segment, ""); err != nil {
				return Rules{}, fmt.Errorf("invalid path pattern %q: %w", text, err)
			}
		}
		rules = append(rules, rule{text: text, segments: segments})
	}
	return Rules{rules: rules}, nil
}

// Match returns the first pattern that matches a clean, slash-separated relative path.
func (r Rules) Match(rel string) (string, bool) {
	segments := strings.Split(strings.ToLower(rel), "/")
	i := slices.IndexFunc(r.rules, func(candidate rule) bool { return candidate.matches(segments) })
	if i < 0 {
		return "", false
	}
	return r.rules[i].text, true
}

// matches avoids backtracking, because the sandbox controls how long and deep a path is.
func (r rule) matches(segments []string) bool {
	// reachable[i] tells whether the pattern so far matches the first i segments.
	reachable := make([]bool, len(segments)+1)
	reachable[0] = true
	for _, pattern := range r.segments {
		if pattern == anyDepth {
			for i := 1; i < len(reachable); i++ {
				reachable[i] = reachable[i] || reachable[i-1]
			}
			continue
		}
		for i := len(segments); i > 0; i-- {
			matched := false
			if reachable[i-1] {
				matched, _ = path.Match(pattern, segments[i-1])
			}
			reachable[i] = matched
		}
		reachable[0] = false
	}
	return reachable[len(segments)]
}
