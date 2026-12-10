package format

import (
	"bytes"
	"context"
	"math"
	"strconv"

	gitlines "github.com/greatliontech/git-go/diff/lines"
)

// Unified is the unified diff from old to new as `pb fmt --diff`
// prints it (REQ-fmt-verb): headed `--- path` and `+++ path`, hunks
// over the lines that differ with three lines of context, a last line
// without a newline noted after it; empty where the two are equal.
func Unified(path string, old, new []byte) []byte {
	return UnifiedNames(path, path, old, new)
}

// UnifiedNames formats a 3-line-context unified diff with explicit old/new
// header labels (for example `/dev/null` and `<path>` when a file is created or
// deleted). Returns nil only when both labels and bytes are equal.
func UnifiedNames(oldName, newName string, old, new []byte) []byte {
	if bytes.Equal(old, new) {
		if oldName == newName {
			return nil
		}
		return []byte("--- " + oldName + "\n+++ " + newName + "\n")
	}
	res, err := gitlines.CompareBytes(context.Background(), old, new, gitlines.Options{
		Algorithm:         gitlines.Minimal(),
		ContextLines:      gitlines.DefaultContextLines,
		MaxComparisonSize: math.MaxInt64,
	})
	if err != nil || len(res.Hunks) == 0 {
		return nil
	}
	var out bytes.Buffer
	out.WriteString("--- " + oldName + "\n+++ " + newName + "\n")
	for _, h := range res.Hunks {
		os, oc := h.OldHeaderRange()
		ns, nc := h.NewHeaderRange()
		out.WriteString("@@ -" + hunkRange(os, oc) + " +" + hunkRange(ns, nc) + " @@\n")
		for _, hl := range h.Lines {
			switch hl.Kind {
			case gitlines.HunkLineContext:
				out.WriteByte(' ')
			case gitlines.HunkLineRemoved:
				out.WriteByte('-')
			case gitlines.HunkLineAdded:
				out.WriteByte('+')
			}
			out.WriteString(hl.Line.ContentWithoutLF())
			out.WriteByte('\n')
			if !hl.Line.HasFinalLF() {
				out.WriteString("\\ No newline at end of file\n")
			}
		}
	}
	return out.Bytes()
}

// hunkRange formats a hunk header side from its OldHeaderRange/NewHeaderRange
// coordinates (`start,count`, or `start` alone when `count == 1`).
func hunkRange(start, count int) string {
	if count == 1 {
		return strconv.Itoa(start)
	}
	return strconv.Itoa(start) + "," + strconv.Itoa(count)
}
