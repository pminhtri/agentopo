package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"

	"agentopo/internal/textdiff"
	"agentopo/internal/workspace"
)

const maxShownFile = 1 << 20

// writeDiffs shows the content of every change that is new to the host.
func writeDiffs(w io.Writer, result *workspace.StoredResult, items []workspace.Item) error {
	for _, item := range items {
		if item.Status != workspace.Pending && item.Status != workspace.Conflict {
			continue
		}
		fmt.Fprintf(w, "=== %s %s\n", item.Kind, printable(item.Path))
		if item.Withheld && item.Status == workspace.Conflict {
			fmt.Fprintln(w, "Not shown, because fs.deny_read hides your version of this file.")
			fmt.Fprintln(w)
			continue
		}
		before, after, err := result.Contents(item.Change, maxShownFile)
		switch {
		case errors.Is(err, workspace.ErrTooLarge):
			fmt.Fprintln(w, "Not shown, because the file is too large.")
		case err != nil:
			return fmt.Errorf("read %q: %w", item.Path, err)
		case !isText(before) || !isText(after):
			fmt.Fprintf(w, "Binary file, %d bytes here and %d bytes in the sandbox.\n", len(before), len(after))
		default:
			writeDiff(w, string(before), string(after))
		}
		fmt.Fprintln(w)
	}
	return nil
}

func isText(data []byte) bool {
	return utf8.Valid(data) && !bytes.ContainsRune(data, 0)
}

func writeDiff(w io.Writer, before, after string) {
	if before == after {
		fmt.Fprintln(w, "Same content; only the permission to run it differs, or the file is empty.")
		return
	}
	if windowsBreaks(before) && windowsBreaks(after) {
		before, after = strings.ReplaceAll(before, "\r\n", "\n"), strings.ReplaceAll(after, "\r\n", "\n")
	}
	for _, hunk := range textdiff.Compare(before, after) {
		fmt.Fprintln(w, hunk.Header())
		for _, line := range hunk.Lines {
			fmt.Fprintf(w, "%c%s\n", line.Kind, visible(line.Text))
			if line.NoBreak {
				fmt.Fprintln(w, `\ No newline at end of file`)
			}
		}
	}
}

func windowsBreaks(text string) bool {
	return strings.Count(text, "\n") == strings.Count(text, "\r\n")
}

// visible shows characters that could control the terminal or make code look different from what it is.
func visible(line string) string {
	var out strings.Builder
	for _, r := range line {
		if r == '\t' || strconv.IsGraphic(r) {
			out.WriteRune(r)
			continue
		}
		quoted := strconv.QuoteRune(r)
		out.WriteString(quoted[1 : len(quoted)-1])
	}
	return out.String()
}
