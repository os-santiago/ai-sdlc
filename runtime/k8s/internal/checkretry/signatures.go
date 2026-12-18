// Package checkretry classifies a required check that failed on
// infrastructure and requests its one bounded re-run (issue #1358,
// docs/operations/merge-controller.md#infrastructure-retry).
//
// It is deterministic: a versioned table of infrastructure signatures
// (signatures.json, data reviewed like code) is matched line by line against
// the failed step's section of a bounded read of the failed job's log. No model is involved, and no log
// text leaves the package: a classification names only a signature ID of
// the table.
package checkretry

import (
	"bufio"
	_ "embed"
	"errors"
	"io"
	"regexp"
	"regexp/syntax"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
)

// TableVersion is the version of the signature table this release reads.
const TableVersion = "ai-sdlc.check-infra-signatures/v2"

// Bounds of one classification. MaxLogBytes is how much of one job log is
// read, and so bounds the failed step's section that is matched: a failed
// Quarkus step prints thousands of lines of Surefire stack traces after the
// pull that failed, so the section is bounded by bytes, not by lines.
// MaxLineBytes is the longest line matched (a longer line is matched on its
// first MaxLineBytes).
const (
	MaxLogBytes  = 8 << 20
	MaxLineBytes = 4096
	maxTable     = 64 << 10
	maxEntries   = 32
	maxPatterns  = 8
	maxPattern   = 512
)

var ErrTable = errors.New("infrastructure signature table invalid")

//go:embed signatures.json
var defaultTable []byte

// Signature is one infrastructure signature: a line matches it when every
// allOf pattern of one alternative matches the line and none of its noneOf
// patterns does. A killedStep signature (a lost runner) matches only a log
// whose step never reported its process exit: a candidate that prints the
// runner's message and then fails reports one.
type Signature struct {
	ID           string
	KilledStep   bool
	alternatives []alternative
	filter       prefilter
}

type alternative struct {
	all, none []*regexp.Regexp
}

// literal is one required substring of a signature's prefilter: when fold
// is set the literal is the fold-min form and is searched in the fold-min
// form of the line, otherwise it is searched in the line as is.
type literal struct {
	s    string
	fold bool
}

// need is one necessary condition of a prefilter: a matching line holds at
// least one of the literals.
type need struct {
	any []literal
}

// prefilter is the cheap necessary condition for a signature to match a
// line, derived at parse time from the allOf patterns of its alternatives:
// a line can match only when it satisfies every need of one alternative
// (an alternative whose patterns yield no literal is never ruled out).
// The filter is exact about what it rules out: a line the signature's
// patterns can match always passes, so the scan's result never changes.
type prefilter struct {
	alts [][]need
}

// maybe reports whether the line can still match the signature; it is false
// only when every alternative has a need the line does not satisfy.
func (f prefilter) maybe(l *lineText) bool {
	for _, alt := range f.alts {
		ok := true
		for _, n := range alt {
			found := false
			for _, lit := range n.any {
				if lit.fold {
					found = strings.Contains(l.fold(), lit.s)
				} else {
					found = strings.Contains(l.raw, lit.s)
				}
				if found {
					break
				}
			}
			if !found {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

// lineText is one log line with its fold-min form computed on first use:
// the form maps every rune to the smallest of its Unicode simple-fold orbit
// (ASCII letters to upper case), so a case-insensitive literal is searched
// on it exactly.
type lineText struct {
	raw    string
	folded string
	done   bool
}

func (l *lineText) fold() string {
	if !l.done {
		l.folded = foldText(l.raw)
		l.done = true
	}
	return l.folded
}

func foldText(s string) string {
	ascii := true
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			ascii = false
			break
		}
	}
	if ascii {
		return strings.ToUpper(s)
	}
	return strings.Map(foldMin, s)
}

// foldMin maps a rune to the smallest of its Unicode simple-fold orbit, the
// form RE2's case-insensitive matching compares.
func foldMin(r rune) rune {
	min := r
	for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
		if f < min {
			min = f
		}
	}
	return min
}

// needs extracts the necessary conditions of a pattern as literal
// disjunctions a matching line satisfies: an exact literal, every literal
// condition of a concatenation, one merged disjunction of an alternation
// whose every branch yields literals, or the conditions of a repeat matched
// at least once. A construct with no required literal (a character class,
// an optional or unbounded-optional repeat, a boundary) yields none.
func needs(pattern string) ([]need, bool) {
	re, e := syntax.Parse(pattern, syntax.Perl)
	if e != nil {
		return nil, false
	}
	return subNeeds(re.Simplify()), true
}

func subNeeds(re *syntax.Regexp) []need {
	switch re.Op {
	case syntax.OpLiteral:
		if len(re.Rune) == 0 {
			return nil
		}
		s := string(re.Rune)
		// regexp also matches RuneError against invalid bytes, which need
		// not contain the UTF-8 encoding of the literal.
		if strings.ContainsRune(s, utf8.RuneError) {
			return nil
		}
		if re.Flags&syntax.FoldCase != 0 {
			return []need{{any: []literal{{s: strings.Map(foldMin, s), fold: true}}}}
		}
		return []need{{any: []literal{{s: s}}}}
	case syntax.OpConcat:
		out := []need{}
		for _, sub := range re.Sub {
			out = append(out, subNeeds(sub)...)
		}
		return out
	case syntax.OpAlternate:
		merged := []literal{}
		for _, sub := range re.Sub {
			n := subNeeds(sub)
			if len(n) == 0 {
				return nil
			}
			for _, d := range n {
				merged = append(merged, d.any...)
			}
		}
		return []need{{any: merged}}
	case syntax.OpCapture:
		return subNeeds(re.Sub[0])
	case syntax.OpPlus:
		return subNeeds(re.Sub[0])
	case syntax.OpRepeat:
		if re.Min == 0 {
			return nil
		}
		return subNeeds(re.Sub[0])
	default:
		return nil
	}
}

// Table is a parsed signature table.
type Table struct {
	Version    string
	Signatures []Signature
}

var signatureID = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)

// ParseTable parses and validates a signature table: the known version,
// one to maxEntries signatures with unique IDs, each with one to
// maxPatterns alternatives of one to maxPatterns valid RE2 patterns.
func ParseTable(raw []byte) (Table, error) {
	if len(raw) == 0 || len(raw) > maxTable {
		return Table{}, ErrTable
	}
	var doc struct {
		Version     string `json:"version"`
		Description string `json:"description"`
		Signatures  []struct {
			ID          string `json:"id"`
			Description string `json:"description"`
			KilledStep  bool   `json:"killedStep"`
			AnyOf       []struct {
				AllOf  []string `json:"allOf"`
				NoneOf []string `json:"noneOf"`
			} `json:"anyOf"`
		} `json:"signatures"`
	}
	if authority.DecodeStrict(raw, &doc) != nil || doc.Version != TableVersion || len(doc.Signatures) == 0 || len(doc.Signatures) > maxEntries {
		return Table{}, ErrTable
	}
	t := Table{Version: doc.Version}
	seen := map[string]bool{}
	for _, s := range doc.Signatures {
		if !signatureID.MatchString(s.ID) || seen[s.ID] || strings.TrimSpace(s.Description) == "" || len(s.AnyOf) == 0 || len(s.AnyOf) > maxPatterns {
			return Table{}, ErrTable
		}
		seen[s.ID] = true
		sig := Signature{ID: s.ID, KilledStep: s.KilledStep}
		for _, a := range s.AnyOf {
			if len(a.AllOf) == 0 || len(a.AllOf) > maxPatterns || len(a.NoneOf) > maxPatterns {
				return Table{}, ErrTable
			}
			all, ok := compile(a.AllOf)
			none, ok2 := compile(a.NoneOf)
			if !ok || !ok2 {
				return Table{}, ErrTable
			}
			sig.alternatives = append(sig.alternatives, alternative{all: all, none: none})
			alt := []need{}
			for _, pattern := range a.AllOf {
				n, ok := needs(pattern)
				if !ok {
					return Table{}, ErrTable
				}
				alt = append(alt, n...)
			}
			sig.filter.alts = append(sig.filter.alts, alt)
		}
		t.Signatures = append(t.Signatures, sig)
	}
	return t, nil
}

func compile(patterns []string) ([]*regexp.Regexp, bool) {
	out := []*regexp.Regexp{}
	for _, pattern := range patterns {
		if pattern == "" || len(pattern) > maxPattern {
			return nil, false
		}
		re, e := regexp.Compile(pattern)
		if e != nil || re.MatchString("") {
			return nil, false
		}
		out = append(out, re)
	}
	return out, true
}

// DefaultTable is the table this release ships (signatures.json).
func DefaultTable() Table {
	t, e := ParseTable(defaultTable)
	if e != nil {
		panic("checkretry: shipped signature table invalid")
	}
	return t
}

// IDs lists the table's signature IDs in table order.
func (t Table) IDs() []string {
	out := []string{}
	for _, s := range t.Signatures {
		out = append(out, s.ID)
	}
	return out
}

// MatchLine returns the ID of the first signature the line matches, or "".
// killed reports whether the step was killed (no process exit reported):
// only then may a killedStep signature match.
func (t Table) MatchLine(line string, killed bool) string {
	l := lineText{raw: line}
	for _, s := range t.Signatures {
		if s.KilledStep && !killed {
			continue
		}
		if !s.filter.maybe(&l) {
			continue
		}
		for _, a := range s.alternatives {
			if matchAll(a.all, line) && !matchAny(a.none, line) {
				return s.ID
			}
		}
	}
	return ""
}

func matchAll(res []*regexp.Regexp, line string) bool {
	for _, re := range res {
		if !re.MatchString(line) {
			return false
		}
	}
	return true
}

func matchAny(res []*regexp.Regexp, line string) bool {
	for _, re := range res {
		if re.MatchString(line) {
			return true
		}
	}
	return false
}

// Markers of a GitHub Actions job log, anchored to the runner's own line
// prefix (the line's UTC timestamp, a space, then the marker): a step
// starts with a "##[group]Run " line, an error annotation is a "##[error]"
// line, and a run step whose process exited reports "##[error]Process
// completed with exit code N". The runner timestamps step output too.
// Anchoring ignores mid-line quotes, but a marker at the start of step
// output is indistinguishable from a runner marker.
var (
	linePrefix  = `^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]+Z `
	stepStart   = regexp.MustCompile(linePrefix + `##\[group\]Run `)
	errorMarker = regexp.MustCompile(linePrefix + `##\[error\]`)
	processExit = regexp.MustCompile(linePrefix + `##\[error\]Process completed with exit code [0-9]+`)
)

// Scan reads at most limit bytes of a job log and matches the failed step's
// own section: every line of the step (since its last "##[group]Run " line)
// up to and including the first "##[error]" annotation. Markers must
// immediately follow the timestamp, even when printed by a step. Lines
// outside that section and logs without an error annotation never match.
// Within the section a pull that recovered before a real failure of the
// same step still matches: the match buys only the head's one re-run, and
// the re-run's own failure is refused like any other. A line longer than
// MaxLineBytes is matched on its first MaxLineBytes. It returns the ID of
// the first signature (table order) a line of the section matches, or ""
// for none. Lines are matched as they are read and only the matched
// signatures are kept; the log is never kept or returned, and only the
// error of the reader is returned.
//
// A line is tried against a signature's patterns only when the signature's
// prefilter of required literals cannot rule it out, and matching stops
// once every signature matched or once the result cannot change anymore
// (the section ended and no matched killedStep signature still waits on the
// process-exit check).
func (t Table) Scan(r io.Reader, limit int64) (string, error) {
	reader := bufio.NewReaderSize(io.LimitReader(r, limit), MaxLineBytes)
	line := make([]byte, 0, MaxLineBytes)
	// matched[i] is set when a line of the current section matched
	// signature i; killedStep is decided once the whole log is read.
	// pending is the count of signatures not yet matched: once it reaches 0
	// no line is tried against a pattern.
	matched := make([]bool, len(t.Signatures))
	pending := len(t.Signatures)
	failed, killed := false, true
	for {
		chunk, prefix, e := reader.ReadLine()
		if len(line) < MaxLineBytes {
			room := MaxLineBytes - len(line)
			if len(chunk) > room {
				chunk = chunk[:room]
			}
			line = append(line, chunk...)
		}
		if e == nil && prefix {
			continue
		}
		if len(line) > 0 {
			text := string(line)
			// Every anchored marker holds a "##[" after the prefix: a line
			// without it is no marker and skips the marker patterns.
			marker := strings.Contains(text, "##[")
			if !failed {
				if marker && stepStart.MatchString(text) {
					clear(matched)
					pending = len(t.Signatures)
				}
				if pending > 0 {
					pending -= t.matchInto(matched, text)
				}
				failed = marker && errorMarker.MatchString(text)
				if failed && !t.killedOpen(matched) {
					break
				}
			}
			if marker && processExit.MatchString(text) {
				killed = false
				if failed {
					break
				}
			}
		}
		line = line[:0]
		if e == io.EOF {
			break
		}
		if e != nil {
			return "", e
		}
	}
	if !failed {
		return "", nil
	}
	for i, s := range t.Signatures {
		if matched[i] && (!s.KilledStep || killed) {
			return s.ID, nil
		}
	}
	return "", nil
}

// killedOpen reports whether a matched signature is a killedStep one, whose
// match still waits on whether the step reported its process exit: only
// then does the rest of the log still change the result.
func (t Table) killedOpen(matched []bool) bool {
	for i, s := range t.Signatures {
		if matched[i] && s.KilledStep {
			return true
		}
	}
	return false
}

// matchInto marks every signature the line matches, killedStep included,
// and returns how many were newly marked. The prefilter rules a signature
// out only when no alternative's literal needs all hold: a line the
// signature's patterns can match is never skipped.
func (t Table) matchInto(matched []bool, line string) int {
	l := lineText{raw: line}
	n := 0
	for i, s := range t.Signatures {
		if matched[i] || !s.filter.maybe(&l) {
			continue
		}
		for _, a := range s.alternatives {
			if matchAll(a.all, line) && !matchAny(a.none, line) {
				matched[i] = true
				n++
				break
			}
		}
	}
	return n
}
