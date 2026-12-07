// Package reviewview builds the independent review's deterministic view of
// a candidate's changes (issue #1026): the changed hunks of each file the
// candidate changed, from the verified delta, never from the model. The
// review broker puts them first in a compressed read of a changed file
// (Changes.Rewrite), and the review assignment lists each changed file's
// changed lines and the test methods the candidate added or modified
// (Changes.Note).
package reviewview

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"strings"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// Bounds of the view. They keep the review's existing size bounds: a
// rewritten read result is never larger than the compressed one it replaces,
// and the note is optional body text that is dropped when it does not fit.
const (
	// HunkContext is the number of unchanged lines shown around a change.
	HunkContext = 3
	// MaxHunkBytes bounds the changed-hunk section of one read view.
	MaxHunkBytes = 4000
	// maxLineBytes bounds one shown line; a longer one is cut.
	maxLineBytes = 240
	// MaxNoteBytes bounds the assignment note.
	MaxNoteBytes = 6000
	// maxRanges bounds the changed line ranges listed per file.
	maxRanges = 20
	// maxMethods bounds the test methods listed per file and kind.
	maxMethods = 40
	// maxMethodName bounds one listed method name.
	maxMethodName = 128
)

// File is one file the candidate added or modified, with its changed hunks
// (HunkContext lines of context) and the test methods those hunks add or
// modify. A deleted or binary file has no File.
type File struct {
	Path  string
	Hunks []candidate.Hunk
	// Units is the candidate file's length in UTF-16 code units, the unit
	// SCC measures a tool result in (compressedLength).
	Units    int
	Added    []string
	Modified []string
	// Test reports whether the file holds test methods (TestMethods).
	Test bool
}

// Changes is the review's view of a candidate's changes, in delta order.
// Its zero value has no files: Rewrite then changes nothing and Note is "".
type Changes struct{ Files []File }

// New builds the view of delta applied to source. Both come from the
// verified candidate (reviewflow.prepare checks the candidate tree digest),
// so nothing in it is authored by the review model. A file with a NUL byte
// on either side (binary for git) is left out, as Patch refuses it.
func New(source workspacebundle.Bundle, delta candidate.Delta) Changes {
	before := map[string][]byte{}
	for _, f := range source.Files {
		before[f.Path] = f.Data
	}
	var c Changes
	for _, change := range delta.Changes {
		if change.After == nil {
			continue
		}
		old, updated := before[change.Path], change.After.Data
		if bytes.IndexByte(old, 0) >= 0 || bytes.IndexByte(updated, 0) >= 0 {
			continue
		}
		hunks := candidate.Hunks(old, updated, HunkContext)
		if len(hunks) == 0 {
			continue
		}
		f := File{Path: change.Path, Hunks: hunks, Units: utf16Units(string(updated))}
		f.Added, f.Modified, f.Test = TestMethods(change.Path, old, updated, hunks)
		c.Files = append(c.Files, f)
	}
	return c
}

// utf16Units is the length of text in UTF-16 code units, as JavaScript's
// String length (an invalid byte decodes to one U+FFFD).
func utf16Units(text string) int {
	n := 0
	for _, r := range text {
		n++
		if r >= 0x10000 {
			n++
		}
	}
	return n
}

func (c Changes) file(name string) (File, bool) {
	for _, f := range c.Files {
		if f.Path == name {
			return f, true
		}
	}
	return File{}, false
}

// noteEntry is one file of the assignment note.
type noteEntry struct {
	Path                string    `json:"path"`
	ChangedLines        []string  `json:"changedLines"`
	AddedTestMethods    *[]string `json:"addedTestMethods,omitempty"`
	ModifiedTestMethods *[]string `json:"modifiedTestMethods,omitempty"`
}

// NotePrefix starts the assignment note.
const NotePrefix = "\n\nCandidate changes, extracted deterministically from the verified diff (changedLines are candidate line ranges to read with read_file offset and limit; for a test file, the test methods whose declaration or body the candidate added or modified, found by name pattern: JUnit @Test-style annotations, pytest def test_*): "

// Note is the review data's list of the candidate's changes: per changed
// file, its changed candidate line ranges and, for a test file, the test
// methods the candidate added or modified. It is "" when there are no
// changes. Files that do not fit MaxNoteBytes are left out, and the note
// then says so. Method names are repository text: the note is placed in the
// assignment body, which the review prompt fences as untrusted data.
func (c Changes) Note() string {
	if len(c.Files) == 0 {
		return ""
	}
	var entries []noteEntry
	omitted := 0
	encode := func(entries []noteEntry, omitted int) string {
		raw, _ := json.Marshal(entries)
		text := NotePrefix + string(raw) + "."
		if omitted > 0 {
			text += fmt.Sprintf(" %d more changed files are not listed here.", omitted)
		}
		return text
	}
	for i, f := range c.Files {
		e := noteEntry{Path: f.Path, ChangedLines: changedRanges(f.Hunks)}
		if f.Test {
			// A test file lists both, empty when its changes touch no
			// test method of that kind.
			added, modified := append([]string{}, f.Added...), append([]string{}, f.Modified...)
			e.AddedTestMethods, e.ModifiedTestMethods = &added, &modified
		}
		if len(encode(append(entries, e), len(c.Files)-i-1)) > MaxNoteBytes {
			omitted = len(c.Files) - i
			break
		}
		entries = append(entries, e)
	}
	if len(entries) == 0 {
		return ""
	}
	return encode(entries, omitted)
}

// changedRanges returns the changed candidate line ranges of hunks ("a-b",
// or "a" for one line), without context lines, at most maxRanges: one per
// run of changes, from its first to its last added line, or the line before
// a run that only removes lines.
func changedRanges(hunks []candidate.Hunk) []string {
	var out []string
	add := func(first, last int) bool {
		if len(out) == maxRanges {
			out = append(out, "...")
			return false
		}
		if first == last {
			out = append(out, fmt.Sprint(first))
		} else {
			out = append(out, fmt.Sprintf("%d-%d", first, last))
		}
		return true
	}
	for _, h := range hunks {
		for k := 0; k < len(h.Lines); {
			if h.Lines[k].Kind == ' ' {
				k++
				continue
			}
			first, last, at := 0, 0, h.Lines[k].New
			for ; k < len(h.Lines) && h.Lines[k].Kind != ' '; k++ {
				if h.Lines[k].Kind == '+' {
					if first == 0 {
						first = h.Lines[k].New
					}
					last = h.Lines[k].New
				}
			}
			if first == 0 {
				first, last = max(1, at-1), max(1, at-1)
			}
			if !add(first, last) {
				return out
			}
		}
	}
	return out
}

// Test method patterns. Names are kept only when they are plain
// identifiers, so the list carries no other repository text.
var (
	junitAnnotation = regexp.MustCompile(`^\s*@(?:[A-Za-z_][\w]*\.)*(?:Test|ParameterizedTest|RepeatedTest|TestFactory|TestTemplate)\b`)
	annotation      = regexp.MustCompile(`@[A-Za-z_][\w.]*(?:\([^)]*\))?`)
	declaration     = regexp.MustCompile(`([A-Za-z_$][\w$]*)\s*\(`)
	pytestFunction  = regexp.MustCompile(`^(\s*)(?:async\s+)?def\s+(test\w*)\s*\(`)
	identifier      = regexp.MustCompile(`^[A-Za-z_$][\w$]*$`)
	blockExpression = regexp.MustCompile(`^\s*[A-Za-z_][\w.]*(?:<[^>]*>)?\s*(?:\([^)]*\))?\s*\{`)
	notMethod       = map[string]bool{"if": true, "for": true, "while": true, "switch": true, "catch": true, "return": true, "new": true, "synchronized": true}
)

// TestMethods returns the test methods of a changed file whose declaration
// the hunks add (added) or whose body they otherwise change (modified),
// each in file order and at most maxMethods, and whether the candidate file
// holds test methods at all. An added line counts against the candidate's
// methods (by candidate line), a removed line against the base file's
// methods (by base line), so removing a method's last statement modifies it
// and removing a blank line between two methods modifies neither. Java and
// Kotlin files use JUnit-style annotations (@Test, @ParameterizedTest,
// @RepeatedTest, @TestFactory, @TestTemplate) and a method spans from its
// annotation to the brace that closes its body; Python test files
// (test_*.py, *_test.py) use pytest def test_* functions, which span to the
// next line indented no deeper. The extraction is a deterministic name
// pattern, not a parser: it is a checklist for the review, which still
// reads the code.
func TestMethods(name string, old, data []byte, hunks []candidate.Hunk) (added, modified []string, test bool) {
	spans := testSpans(name, data)
	if len(spans) == 0 {
		return nil, nil, false
	}
	adds, removals := map[int]bool{}, map[int]bool{}
	for _, h := range hunks {
		for _, line := range h.Lines {
			switch line.Kind {
			case '+':
				adds[line.New] = true
			case '-':
				removals[line.Old] = true
			}
		}
	}
	// Methods of the base file a removal fell in, by name.
	removedFrom := map[string]bool{}
	for _, s := range testSpans(name, old) {
		if touched(removals, s) {
			removedFrom[s.name] = true
		}
	}
	for _, s := range spans {
		switch {
		case adds[s.declaration]:
			if len(added) < maxMethods {
				added = append(added, s.name)
			}
		case touched(adds, s) || removedFrom[s.name]:
			if len(modified) < maxMethods {
				modified = append(modified, s.name)
			}
		}
	}
	return added, modified, true
}

// testSpans returns the test methods of one version of a file (TestMethods).
func testSpans(name string, data []byte) []methodSpan {
	lines := strings.Split(string(data), "\n")
	switch path.Ext(name) {
	case ".java", ".kt":
		return junitSpans(lines)
	case ".py":
		base := path.Base(name)
		if strings.HasPrefix(base, "test_") || strings.HasSuffix(base, "_test.py") {
			return pytestSpans(lines)
		}
	}
	return nil
}

// methodSpan is one test method: its name, its declaration line and the
// candidate lines it spans (1-based, inclusive).
type methodSpan struct {
	name                     string
	declaration, first, last int
}

func touched(changes map[int]bool, s methodSpan) bool {
	for n := range changes {
		if n >= s.first && n <= s.last {
			return true
		}
	}
	return false
}

// junitSpans finds annotated test methods. The declaration is the first
// identifier followed by "(" on the annotation's line (after its
// annotations) or within the next few lines.
func junitSpans(lines []string) []methodSpan {
	var spans []methodSpan
	for i := 0; i < len(lines); i++ {
		if !junitAnnotation.MatchString(lines[i]) {
			continue
		}
		at, name := -1, ""
		for k := i; k < len(lines) && k < i+8; k++ {
			text := strings.TrimSpace(annotation.ReplaceAllString(lines[k], ""))
			if text == "" {
				continue
			}
			for _, m := range declaration.FindAllStringSubmatch(text, -1) {
				if !notMethod[m[1]] {
					name = m[1]
					break
				}
			}
			if name != "" {
				at = k
				break
			}
			if strings.ContainsAny(text, "{;") {
				break
			}
		}
		if at < 0 || !identifier.MatchString(name) || len(name) > maxMethodName {
			continue
		}
		last := braceEnd(lines, at)
		spans = append(spans, methodSpan{name: name, declaration: at + 1, first: i + 1, last: last + 1})
		i = max(i, last)
	}
	return spans
}

// braceEnd returns the line on which the body opened at or after from
// closes, ignoring braces in string and character literals and in line
// comments. A method without an opening brace ends on its declaration: one
// whose signature reaches a top-level "=" first (a Kotlin expression body,
// except a call with a trailing lambda such as "= runTest {", which is a
// block),
// or reaches an annotation line, or has no brace within a few lines (an
// abstract method), so the next method's brace is never taken as its own.
func braceEnd(lines []string, from int) int {
	depth, parens, opened := 0, 0, false
	for k := from; k < len(lines) && k < from+2000; k++ {
		if !opened && (k > from+3 || (k > from && strings.HasPrefix(strings.TrimSpace(lines[k]), "@"))) {
			return from
		}
		quote := byte(0)
		line := lines[k]
		for j := 0; j < len(line); j++ {
			ch := line[j]
			switch {
			case quote != 0:
				if ch == '\\' {
					j++
				} else if ch == quote {
					quote = 0
				}
			case ch == '"' || ch == '\'':
				quote = ch
			case ch == '/' && j+1 < len(line) && line[j+1] == '/':
				j = len(line)
			case !opened && ch == '(':
				parens++
			case !opened && ch == ')':
				parens--
			case !opened && parens == 0 && ch == '=' && (j+1 == len(line) || line[j+1] != '='):
				// An expression body ends on its declaration, unless it is
				// a call with a trailing lambda (= runTest { ... }), whose
				// braces are then the body.
				// The call may also start on the next non-blank line.
				if !blockExpression.MatchString(line[j+1:]) && !(strings.TrimSpace(line[j+1:]) == "" && blockExpression.MatchString(nextNonBlank(lines, k))) {
					return from
				}
			case ch == '{':
				depth++
				opened = true
			case ch == '}':
				depth--
				if opened && depth == 0 {
					return k
				}
			}
		}
	}
	if !opened {
		return from
	}
	return min(len(lines), from+2000) - 1
}

// nextNonBlank returns the first non-blank line after k, or "".
func nextNonBlank(lines []string, k int) string {
	for n := k + 1; n < len(lines) && n <= k+3; n++ {
		if strings.TrimSpace(lines[n]) != "" {
			return lines[n]
		}
	}
	return ""
}

// pytestSpans finds pytest test functions (and methods of test classes).
func pytestSpans(lines []string) []methodSpan {
	var spans []methodSpan
	for i, line := range lines {
		m := pytestFunction.FindStringSubmatch(line)
		if m == nil || len(m[2]) > maxMethodName {
			continue
		}
		indent := len(m[1])
		last := i
		for k := i + 1; k < len(lines); k++ {
			text := strings.TrimRight(lines[k], " \t\r")
			if text == "" {
				continue
			}
			if len(text)-len(strings.TrimLeft(text, " \t")) <= indent {
				break
			}
			last = k
		}
		first := i
		for first > 0 && strings.HasPrefix(strings.TrimSpace(lines[first-1]), "@") {
			first--
		}
		spans = append(spans, methodSpan{name: m[2], declaration: i + 1, first: first + 1, last: last + 1})
	}
	return spans
}
