package candidate

import (
	"bytes"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// MaxGitDiffBytes bounds a diff ApplyGitDiff reads: the catalog's
// apply-candidate limit (tektontasks.MaxCandidateBytes).
const MaxGitDiffBytes = 768 * 1024

// ApplyGitDiff applies a text diff, in the shape git diff writes it without
// renames, to source and returns the resulting tree. It is strict, and never
// more permissive than git apply (without --unidiff-zero): every hunk must
// change a line and match the file exactly where git tries it first (at its
// new start in the partly patched file, or at the start for an old start of
// 0 or 1), with no offset, fuzz or whitespace leniency; a hunk without
// trailing context must end the file; each path appears once; only regular
// files of mode 100644 or 100755 without a NUL byte are changed. Binary patches, renames, copies,
// symbolic links and submodules are refused, as is a result that is not a
// valid bundle. It never reads a filesystem or runs a program. An empty diff
// returns source unchanged.
func ApplyGitDiff(source workspacebundle.Bundle, diff string) (workspacebundle.Bundle, error) {
	if source.Validate() != nil || len(diff) > MaxGitDiffBytes || (diff != "" && !strings.HasSuffix(diff, "\n")) {
		return workspacebundle.Bundle{}, ErrInvalid
	}
	files := map[string]workspacebundle.File{}
	for _, f := range source.Files {
		files[f.Path] = f
	}
	lines := strings.Split(strings.TrimSuffix(diff, "\n"), "\n")
	if diff == "" {
		lines = nil
	}
	seen := map[string]bool{}
	for i := 0; i < len(lines); {
		section, next, err := parseSection(lines, i)
		if err != nil || seen[section.path] {
			return workspacebundle.Bundle{}, ErrInvalid
		}
		seen[section.path] = true
		if err = section.apply(files); err != nil {
			return workspacebundle.Bundle{}, err
		}
		i = next
	}
	result := workspacebundle.Bundle{Version: source.Version, SourceSHA: source.SourceSHA, Files: make([]workspacebundle.File, 0, len(files))}
	for _, f := range files {
		result.Files = append(result.Files, f)
	}
	sort.Slice(result.Files, func(i, j int) bool { return result.Files[i].Path < result.Files[j].Path })
	if result.Validate() != nil {
		return workspacebundle.Bundle{}, ErrInvalid
	}
	return result, nil
}

type hunkLine struct {
	kind byte // ' ', '-' or '+'
	text string
}

type hunk struct {
	oldStart, oldCount int
	newStart           int
	// trailing is the number of context lines after the last change.
	trailing int
	lines    []hunkLine
}

type section struct {
	path             string
	created, deleted bool
	oldMode, newMode uint32
	hunks            []hunk
}

var hunkHeader = regexp.MustCompile(`^@@ -([0-9]{1,9})(?:,([0-9]{1,9}))? \+([0-9]{1,9})(?:,([0-9]{1,9}))? @@`)

const noNewline = `\ No newline at end of file`

// parseSection reads the "diff --git" section that starts at lines[i] and
// returns it with the index of the line after it.
func parseSection(lines []string, i int) (section, int, error) {
	var s section
	rest, ok := strings.CutPrefix(lines[i], "diff --git ")
	if !ok {
		return s, 0, ErrInvalid
	}
	if s.path, ok = gitHeaderPath(rest); !ok || !workspacebundle.ValidPath(s.path) {
		return s, 0, ErrInvalid
	}
	i++
	for ; i < len(lines) && !strings.HasPrefix(lines[i], "diff --git ") && !strings.HasPrefix(lines[i], "--- "); i++ {
		line := lines[i]
		var mode *uint32
		switch {
		case strings.HasPrefix(line, "index "):
			continue
		case strings.HasPrefix(line, "new file mode "):
			s.created, mode, line = true, &s.newMode, strings.TrimPrefix(line, "new file mode ")
		case strings.HasPrefix(line, "deleted file mode "):
			s.deleted, mode, line = true, &s.oldMode, strings.TrimPrefix(line, "deleted file mode ")
		case strings.HasPrefix(line, "old mode "):
			mode, line = &s.oldMode, strings.TrimPrefix(line, "old mode ")
		case strings.HasPrefix(line, "new mode "):
			mode, line = &s.newMode, strings.TrimPrefix(line, "new mode ")
		default:
			// Binary patches, renames, copies and anything else.
			return s, 0, ErrInvalid
		}
		if *mode != 0 {
			return s, 0, ErrInvalid
		}
		switch line {
		case "100644":
			*mode = 0644
		case "100755":
			*mode = 0755
		default:
			return s, 0, ErrInvalid
		}
	}
	switch {
	case s.created && (s.deleted || s.oldMode != 0),
		s.deleted && s.newMode != 0,
		!s.created && !s.deleted && (s.oldMode == 0) != (s.newMode == 0):
		return s, 0, ErrInvalid
	}
	if i == len(lines) || !strings.HasPrefix(lines[i], "--- ") {
		return s, i, nil
	}
	if i+1 == len(lines) {
		return s, 0, ErrInvalid
	}
	oldName, newName := "a/"+s.path, "b/"+s.path
	if s.created {
		oldName = "/dev/null"
	}
	if s.deleted {
		newName = "/dev/null"
	}
	if name, ok := patchName(lines[i], "--- "); !ok || name != oldName {
		return s, 0, ErrInvalid
	}
	if name, ok := patchName(lines[i+1], "+++ "); !ok || name != newName {
		return s, 0, ErrInvalid
	}
	i += 2
	for i < len(lines) && strings.HasPrefix(lines[i], "@@ ") {
		var h hunk
		var err error
		if h, i, err = parseHunk(lines, i); err != nil {
			return s, 0, err
		}
		s.hunks = append(s.hunks, h)
	}
	if len(s.hunks) == 0 || (i < len(lines) && !strings.HasPrefix(lines[i], "diff --git ")) {
		return s, 0, ErrInvalid
	}
	return s, i, nil
}

// parseHunk reads the hunk whose header is lines[i].
func parseHunk(lines []string, i int) (hunk, int, error) {
	m := hunkHeader.FindStringSubmatch(lines[i])
	if m == nil {
		return hunk{}, 0, ErrInvalid
	}
	count := func(s string) int {
		if s == "" {
			return 1
		}
		n, _ := strconv.Atoi(s)
		return n
	}
	h := hunk{oldCount: count(m[2])}
	h.oldStart, _ = strconv.Atoi(m[1])
	h.newStart, _ = strconv.Atoi(m[3])
	oldLeft, newLeft := h.oldCount, count(m[4])
	if oldLeft+newLeft == 0 || (h.oldStart == 0 && oldLeft != 0) {
		return hunk{}, 0, ErrInvalid
	}
	i++
	for oldLeft > 0 || newLeft > 0 {
		if i == len(lines) || lines[i] == "" {
			return hunk{}, 0, ErrInvalid
		}
		kind := lines[i][0]
		switch kind {
		case ' ':
			oldLeft--
			newLeft--
		case '-':
			oldLeft--
		case '+':
			newLeft--
		default:
			return hunk{}, 0, ErrInvalid
		}
		if oldLeft < 0 || newLeft < 0 {
			return hunk{}, 0, ErrInvalid
		}
		line := hunkLine{kind: kind, text: lines[i][1:] + "\n"}
		i++
		if i < len(lines) && lines[i] == noNewline {
			line.text = strings.TrimSuffix(line.text, "\n")
			i++
		}
		h.lines = append(h.lines, line)
	}
	changed := false
	for _, line := range h.lines {
		if line.kind == ' ' {
			h.trailing++
		} else {
			changed, h.trailing = true, 0
		}
	}
	// git apply refuses a hunk without a change.
	if !changed {
		return hunk{}, 0, ErrInvalid
	}
	return h, i, nil
}

// apply applies the section to files, keyed by path.
func (s section) apply(files map[string]workspacebundle.File) error {
	current, exists := files[s.path]
	if exists == s.created {
		return ErrInvalid
	}
	mode := current.Mode
	if s.oldMode != 0 && !s.created && s.oldMode != mode {
		return ErrInvalid
	}
	if s.newMode != 0 {
		mode = s.newMode
	}
	old := splitLines(current.Data)
	var out strings.Builder
	// Only the last line of a file can lack a newline.
	unterminated := false
	emit := func(line string) error {
		if unterminated {
			return ErrInvalid
		}
		unterminated = !strings.HasSuffix(line, "\n")
		out.WriteString(line)
		return nil
	}
	cursor, written := 0, 0
	if bytes.IndexByte(current.Data, 0) >= 0 {
		// A binary file for git.
		return ErrInvalid
	}
	for _, h := range s.hunks {
		// A hunk without old lines names the line it follows.
		at := h.oldStart - 1
		if h.oldCount == 0 {
			at = h.oldStart
		}
		if at < cursor || at > len(old) {
			return ErrInvalid
		}
		for _, line := range old[cursor:at] {
			if emit(line) != nil {
				return ErrInvalid
			}
		}
		written += at - cursor
		cursor = at
		// git apply (without --unidiff-zero) first tries a hunk at its new
		// start in the partly patched file and takes the first place that
		// matches, so a hunk is applied only where git would try it first:
		// at its new start, or at the start of the file for an old start
		// of 0 or 1, where nothing may precede it in the partly patched
		// file. A hunk without trailing context must also end the file
		// (checked below), as git requires.
		gitAt := max(h.newStart-1, 0)
		if h.oldStart <= 1 {
			gitAt = 0
		}
		if h.trailing > 0 && gitAt != written || h.oldStart <= 1 && (at != 0 || written != 0) {
			return ErrInvalid
		}
		for _, line := range h.lines {
			if line.kind != '+' {
				if cursor == len(old) || old[cursor] != line.text {
					return ErrInvalid
				}
				cursor++
			}
			if line.kind != '-' {
				if emit(line.text) != nil || strings.IndexByte(line.text, 0) >= 0 {
					return ErrInvalid
				}
				written++
			}
		}
		if h.trailing == 0 && cursor != len(old) {
			return ErrInvalid
		}
	}
	for _, line := range old[cursor:] {
		if emit(line) != nil {
			return ErrInvalid
		}
	}
	data := out.String()
	switch {
	case s.deleted:
		if data != "" {
			return ErrInvalid
		}
		delete(files, s.path)
		return nil
	case !s.created && mode == current.Mode && data == string(current.Data):
		// A section that changes nothing.
		return ErrInvalid
	}
	files[s.path] = workspacebundle.File{Path: s.path, Mode: mode, Data: []byte(data)}
	return nil
}

// gitHeaderPath reads the path of a "diff --git" line without renames: both
// names are the same path, with "a/" and "b/" prefixes, each in git's C-style
// quotes when git quotes it (unquoteC).
func gitHeaderPath(rest string) (string, bool) {
	if strings.HasPrefix(rest, `"`) {
		end := closingQuote(rest)
		if end < 0 || end+2 > len(rest) || rest[end+1] != ' ' {
			return "", false
		}
		a, err := unquoteC(rest[:end+1])
		b, err2 := unquoteC(rest[end+2:])
		if err != nil || err2 != nil || !strings.HasPrefix(a, "a/") || "b/"+a[2:] != b {
			return "", false
		}
		return a[2:], true
	}
	if len(rest) < 5 || (len(rest)-5)%2 != 0 {
		return "", false
	}
	path := rest[2 : 2+(len(rest)-5)/2]
	if rest != "a/"+path+" b/"+path {
		return "", false
	}
	return path, true
}

// closingQuote is the index of the quote that ends the quoted string at the
// start of s, or -1.
func closingQuote(s string) int {
	for i := 1; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '"':
			return i
		}
	}
	return -1
}

// patchName reads the name of a "---" or "+++" line: git ends a name that
// contains a space with a tab, and C-style quotes a name with a double
// quote, a backslash or a control character (unquoteC).
func patchName(line, prefix string) (string, bool) {
	name, ok := strings.CutPrefix(line, prefix)
	if !ok {
		return "", false
	}
	name = strings.TrimSuffix(name, "\t")
	if strings.HasPrefix(name, `"`) {
		unquoted, err := unquoteC(name)
		return unquoted, err == nil
	}
	return name, true
}

// unquoteC reverses git's C-style name quoting (quote.c unquote_c_style):
// the whole of s is one double-quoted string whose escapes are \a \b \f
// \n \r \t \v \\ \" and three octal digits whose value fits a byte.
// Anything else, such as Go's \x, \u or a single quote escape, is refused.
func unquoteC(s string) (string, error) {
	if len(s) < 2 || s[0] != '"' || s[len(s)-1] != '"' {
		return "", ErrInvalid
	}
	var out strings.Builder
	for i := 1; i < len(s)-1; i++ {
		c := s[i]
		switch c {
		case '"':
			return "", ErrInvalid
		case '\\':
		default:
			out.WriteByte(c)
			continue
		}
		i++
		if i == len(s)-1 {
			return "", ErrInvalid
		}
		switch c = s[i]; c {
		case 'a':
			out.WriteByte('\a')
		case 'b':
			out.WriteByte('\b')
		case 'f':
			out.WriteByte('\f')
		case 'n':
			out.WriteByte('\n')
		case 'r':
			out.WriteByte('\r')
		case 't':
			out.WriteByte('\t')
		case 'v':
			out.WriteByte('\v')
		case '\\', '"':
			out.WriteByte(c)
		case '0', '1', '2', '3':
			if i+2 >= len(s)-1 || s[i+1] < '0' || s[i+1] > '7' || s[i+2] < '0' || s[i+2] > '7' {
				return "", ErrInvalid
			}
			out.WriteByte((c-'0')<<6 | (s[i+1]-'0')<<3 | (s[i+2] - '0'))
			i += 2
		default:
			return "", ErrInvalid
		}
	}
	return out.String(), nil
}
