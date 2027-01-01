package reviewflow

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/verificationflow"
)

// ErrQuestionIncomplete is returned when the already-satisfied question
// cannot show the reviewer every line the candidate changed: a file's diff
// is larger than its bound, the files together exceed the total bound, a
// file is not valid UTF-8 text, a file line or path holds a character a
// reader may take as a line break or a terminal control (lineSafe), or a
// diff is too large to compute. The
// reviewer is then not asked and the answer is uncertain (issue #1337): a
// confirmation of changes it could not read would resolve the stop on
// evidence nobody judged.
var ErrQuestionIncomplete = errors.New("already-satisfied question incomplete")

// diffContext is the number of unchanged lines shown around a change.
const diffContext = 3

// maxDiffCells bounds the line comparison of one modified file (the lines
// left after the common prefix and suffix, multiplied): beyond it the diff
// is not computed and the question is incomplete.
const maxDiffCells = 1 << 21

// renderTestFiles renders the candidate's changed test files for the
// question, each under a "=== path (ADDED) ===" or "=== path (MODIFIED) ==="
// header line: an added file as every line prefixed "+", a modified file as
// unified diff hunks (diffContext lines of context, "@@ -a,b +c,d @@"
// headers) against its base content. Every content line starts with "+",
// "-" or " ", and a line holding another line break or control character
// is refused (lineSafe), so no file content can begin a line with "===" or
// "@@" and forge a header or a hunk. Each rendered file is bounded by
// maxQuestionFile and all of them by maxQuestionFiles; a file over its
// bound, or past the total, is never cut or left out silently: the whole
// question is ErrQuestionIncomplete.
func renderTestFiles(files []verificationflow.TestFile) (string, error) {
	var b strings.Builder
	for _, f := range files {
		if !utf8.Valid(f.Content) || (f.Before != nil && !utf8.Valid(f.Before)) || !lineSafe(f.Path) {
			return "", ErrQuestionIncomplete
		}
		after, before := splitLines(string(f.Content)), splitLines(string(f.Before))
		if !linesSafe(after) || !linesSafe(before) {
			return "", ErrQuestionIncomplete
		}
		var section string
		if f.Before == nil {
			section = renderAdded(f.Path, after)
		} else {
			hunks, ok := unifiedHunks(before, after)
			if !ok {
				return "", ErrQuestionIncomplete
			}
			section = "=== " + neutralize(f.Path) + " (MODIFIED) ===\n" + neutralize(hunks)
		}
		if len(section) > maxQuestionFile || b.Len()+len(section) > maxQuestionFiles {
			return "", ErrQuestionIncomplete
		}
		b.WriteString(section)
	}
	return b.String(), nil
}

// renderAdded renders an added file: its header and every line prefixed
// "+".
func renderAdded(path string, lines []string) string {
	var b strings.Builder
	b.WriteString("=== " + neutralize(path) + " (ADDED) ===\n")
	for _, line := range lines {
		b.WriteString("+" + neutralize(line) + "\n")
	}
	return b.String()
}

// splitLines splits text into lines without their line ending; a final
// line ending adds no empty line.
func splitLines(text string) []string {
	if text == "" {
		return nil
	}
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	for i, line := range lines {
		lines[i] = strings.TrimSuffix(line, "\r")
	}
	return lines
}

// lineSafe reports whether line holds no character a reader (the model, or
// a language such as Java, which ends a line at a lone CR) may take as a line
// break, or a terminal may act on: a CR left after splitLines, any other C0
// or C1 control character but a tab, DEL, and U+2028/U+2029. Only then does
// the "+", "-" or " " prefix of every rendered line keep file content from
// starting a line that reads as a section or hunk header (issue #1337).
func lineSafe(line string) bool {
	for _, r := range line {
		if (r < 0x20 && r != '\t') || (r >= 0x7f && r <= 0x9f) || r == '\u2028' || r == '\u2029' {
			return false
		}
	}
	return true
}

func linesSafe(lines []string) bool {
	for _, line := range lines {
		if !lineSafe(line) {
			return false
		}
	}
	return true
}

// edit is one line of a line diff: ' ' (in both), '-' (base only) or '+'
// (candidate only), with its 1-based line numbers on each side.
type edit struct {
	op         byte
	text       string
	base, cand int
}

// lineEdits returns the line edits from a to b: the common prefix and
// suffix, and a longest common subsequence of the rest. ok is false when the
// rest exceeds maxDiffCells.
func lineEdits(a, b []string) ([]edit, bool) {
	prefix := 0
	for prefix < len(a) && prefix < len(b) && a[prefix] == b[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < len(a)-prefix && suffix < len(b)-prefix && a[len(a)-1-suffix] == b[len(b)-1-suffix] {
		suffix++
	}
	ma, mb := a[prefix:len(a)-suffix], b[prefix:len(b)-suffix]
	if len(ma)*len(mb) > maxDiffCells {
		return nil, false
	}
	// lcs[i][j] is the LCS length of ma[i:] and mb[j:].
	width := len(mb) + 1
	lcs := make([]int32, (len(ma)+1)*width)
	for i := len(ma) - 1; i >= 0; i-- {
		for j := len(mb) - 1; j >= 0; j-- {
			if ma[i] == mb[j] {
				lcs[i*width+j] = lcs[(i+1)*width+j+1] + 1
			} else if lcs[(i+1)*width+j] >= lcs[i*width+j+1] {
				lcs[i*width+j] = lcs[(i+1)*width+j]
			} else {
				lcs[i*width+j] = lcs[i*width+j+1]
			}
		}
	}
	edits := make([]edit, 0, len(a)+len(b))
	ai, bi := 0, 0
	same := func(text string) {
		ai++
		bi++
		edits = append(edits, edit{' ', text, ai, bi})
	}
	for k := 0; k < prefix; k++ {
		same(a[k])
	}
	i, j := 0, 0
	for i < len(ma) || j < len(mb) {
		switch {
		case i < len(ma) && j < len(mb) && ma[i] == mb[j]:
			same(ma[i])
			i++
			j++
		case i < len(ma) && (j == len(mb) || lcs[(i+1)*width+j] >= lcs[i*width+j+1]):
			// Removals come before additions, as in a unified diff.
			ai++
			edits = append(edits, edit{'-', ma[i], ai, bi})
			i++
		default:
			bi++
			edits = append(edits, edit{'+', mb[j], ai, bi})
			j++
		}
	}
	for k := len(a) - suffix; k < len(a); k++ {
		same(a[k])
	}
	return edits, true
}

// unifiedHunks renders the changes from a to b as unified diff hunks with
// diffContext lines of context; "" when nothing changed. ok is false when
// the diff is too large to compute.
func unifiedHunks(a, b []string) (string, bool) {
	edits, ok := lineEdits(a, b)
	if !ok {
		return "", false
	}
	var out strings.Builder
	for start := 0; start < len(edits); {
		if edits[start].op == ' ' {
			start++
			continue
		}
		// A hunk spans from diffContext lines before this change to
		// diffContext lines after the last change closer than twice that.
		first := max(start-diffContext, 0)
		last := start
		for k := start; k < len(edits); k++ {
			if edits[k].op != ' ' {
				last = k
			} else if k-last > 2*diffContext {
				break
			}
		}
		end := min(last+diffContext+1, len(edits))
		baseStart, baseCount, candStart, candCount := 0, 0, 0, 0
		for _, e := range edits[first:end] {
			if e.op != '+' {
				if baseCount == 0 {
					baseStart = e.base
				}
				baseCount++
			}
			if e.op != '-' {
				if candCount == 0 {
					candStart = e.cand
				}
				candCount++
			}
		}
		if baseCount == 0 {
			baseStart = edits[first].base
		}
		if candCount == 0 {
			candStart = edits[first].cand
		}
		fmt.Fprintf(&out, "@@ -%d,%d +%d,%d @@\n", baseStart, baseCount, candStart, candCount)
		for _, e := range edits[first:end] {
			out.WriteByte(e.op)
			out.WriteString(e.text)
			out.WriteByte('\n')
		}
		start = end
	}
	return out.String(), true
}
