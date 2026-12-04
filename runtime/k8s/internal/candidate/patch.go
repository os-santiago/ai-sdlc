package candidate

import (
	"bytes"
	"fmt"
	"sort"
	"strings"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// patchContext is the number of unchanged lines around a hunk, as git diff.
const patchContext = 3

// Patch renders the change from source to result as a text patch that
// git apply accepts on a checkout of source: one "diff --git" section per
// changed path, in path order with deletions first, and at most one hunk per
// file that spans its first to its last changed line. It is not a minimal
// diff, but it reconstructs result exactly. A change to a file that contains
// a NUL byte (a binary file for git) is refused, as is a patch over limit
// bytes. Equal trees yield "".
func Patch(source, result workspacebundle.Bundle, limit int) (string, error) {
	if source.Validate() != nil || result.Validate() != nil || source.SourceSHA != result.SourceSHA || limit < 0 {
		return "", ErrInvalid
	}
	before, after := map[string]workspacebundle.File{}, map[string]workspacebundle.File{}
	for _, f := range source.Files {
		before[f.Path] = f
	}
	for _, f := range result.Files {
		after[f.Path] = f
	}
	var deleted, changed []string
	for path, a := range before {
		b, ok := after[path]
		switch {
		case !ok:
			deleted = append(deleted, path)
		case a.Mode != b.Mode || !bytes.Equal(a.Data, b.Data):
			changed = append(changed, path)
		}
	}
	for path := range after {
		if _, ok := before[path]; !ok {
			changed = append(changed, path)
		}
	}
	sort.Strings(deleted)
	sort.Strings(changed)
	var out strings.Builder
	for _, path := range append(deleted, changed...) {
		a, aok := before[path]
		b, bok := after[path]
		var from, to *workspacebundle.File
		if aok {
			from = &a
		}
		if bok {
			to = &b
		}
		if err := writeFilePatch(&out, path, from, to); err != nil {
			return "", err
		}
		if out.Len() > limit {
			return "", ErrInvalid
		}
	}
	return out.String(), nil
}

// writeFilePatch writes one file's section. from or to is nil for a created
// or deleted file.
func writeFilePatch(out *strings.Builder, path string, from, to *workspacebundle.File) error {
	var oldData, newData []byte
	if from != nil {
		oldData = from.Data
	}
	if to != nil {
		newData = to.Data
	}
	if bytes.IndexByte(oldData, 0) >= 0 || bytes.IndexByte(newData, 0) >= 0 {
		return ErrInvalid
	}
	a, b := patchPath("a/"+path), patchPath("b/"+path)
	fmt.Fprintf(out, "diff --git %s %s\n", a, b)
	switch {
	case from == nil:
		fmt.Fprintf(out, "new file mode %o\n", 0100000|to.Mode)
		a = "/dev/null"
	case to == nil:
		fmt.Fprintf(out, "deleted file mode %o\n", 0100000|from.Mode)
		b = "/dev/null"
	case from.Mode != to.Mode:
		fmt.Fprintf(out, "old mode %o\nnew mode %o\n", 0100000|from.Mode, 0100000|to.Mode)
	}
	if bytes.Equal(oldData, newData) {
		// A mode change, or an empty file created or deleted: no hunk.
		return nil
	}
	// Git ends a name that contains a space with a tab on these lines, so
	// that a trailing timestamp is not read as part of it.
	fmt.Fprintf(out, "--- %s%s\n+++ %s%s\n", a, nameTab(a), b, nameTab(b))
	writeHunk(out, splitLines(oldData), splitLines(newData))
	return nil
}

// writeHunk writes the single hunk between the common leading and trailing
// lines of two different line lists, with up to patchContext lines of
// context on each side.
func writeHunk(out *strings.Builder, old, updated []string) {
	prefix := 0
	for prefix < len(old) && prefix < len(updated) && old[prefix] == updated[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < len(old)-prefix && suffix < len(updated)-prefix && old[len(old)-1-suffix] == updated[len(updated)-1-suffix] {
		suffix++
	}
	lead, trail := min(prefix, patchContext), min(suffix, patchContext)
	start := prefix - lead
	oldEnd, newEnd := len(old)-suffix+trail, len(updated)-suffix+trail
	fmt.Fprintf(out, "@@ -%s +%s @@\n", hunkRange(start, oldEnd-start), hunkRange(start, newEnd-start))
	writeLines(out, ' ', old[start:prefix])
	writeLines(out, '-', old[prefix:len(old)-suffix])
	writeLines(out, '+', updated[prefix:len(updated)-suffix])
	writeLines(out, ' ', old[len(old)-suffix:oldEnd])
}

// hunkRange is one side of a hunk header: a side with no lines names the line
// before it (0 at the start of the file), and a count of one is implied.
func hunkRange(start, count int) string {
	switch count {
	case 0:
		return fmt.Sprintf("%d,0", start)
	case 1:
		return fmt.Sprintf("%d", start+1)
	}
	return fmt.Sprintf("%d,%d", start+1, count)
}

// writeLines writes lines with a marker; a last line without a newline is
// followed by git's marker for it.
func writeLines(out *strings.Builder, marker byte, lines []string) {
	for _, line := range lines {
		out.WriteByte(marker)
		out.WriteString(line)
		if !strings.HasSuffix(line, "\n") {
			out.WriteString("\n\\ No newline at end of file\n")
		}
	}
}

// splitLines splits data after each newline; a last line without one is kept.
func splitLines(data []byte) []string {
	if len(data) == 0 {
		return nil
	}
	lines := strings.SplitAfter(string(data), "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// patchPath quotes a name as git does with core.quotePath=false. A bundle
// path has no control character or backslash, so only a double quote needs
// quoting.
func patchPath(name string) string {
	if !strings.Contains(name, `"`) {
		return name
	}
	return `"` + strings.ReplaceAll(name, `"`, `\"`) + `"`
}

func nameTab(name string) string {
	if strings.Contains(name, " ") {
		return "\t"
	}
	return ""
}
