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
	"strings"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
)

// TableVersion is the version of the signature table this release reads.
const TableVersion = "ai-sdlc.check-infra-signatures/v1"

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
}

type alternative struct {
	all, none []*regexp.Regexp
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
	for _, s := range t.Signatures {
		if s.KilledStep && !killed {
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

// Markers of a GitHub Actions job log: a step starts with a "##[group]Run "
// line, an error annotation is a "##[error]" line, and a run step whose
// process exited reports "##[error]Process completed with exit code N".
var (
	stepStart   = regexp.MustCompile(`##\[group\]Run `)
	errorMarker = regexp.MustCompile(`##\[error\]`)
	processExit = regexp.MustCompile(`##\[error\]Process completed with exit code [0-9]+`)
)

// Scan reads at most limit bytes of a job log and matches the failed step's
// own section: every line of the step (since its last "##[group]Run " line)
// up to and including the first "##[error]" annotation, the failure. Lines
// of earlier steps and lines after the failure are never matched, and
// neither is a log without an error annotation. Within the section a pull
// that recovered before a real failure of the same step still matches: the
// match buys only the head's one re-run, and the re-run's own failure is
// refused like any other. A line longer than MaxLineBytes is matched on its
// first MaxLineBytes. It returns the ID of the first signature (table order)
// a line of the section matches, or "" for none. Lines are matched as they
// are read and only the matched signatures are kept; the log is never kept
// or returned, and only the error of the reader is returned.
func (t Table) Scan(r io.Reader, limit int64) (string, error) {
	reader := bufio.NewReaderSize(io.LimitReader(r, limit), MaxLineBytes)
	line := make([]byte, 0, MaxLineBytes)
	// matched[i] is set when a line of the current section matched
	// signature i; killedStep is decided once the whole log is read.
	matched := make([]bool, len(t.Signatures))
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
			if !failed {
				if stepStart.MatchString(text) {
					clear(matched)
				}
				t.matchInto(matched, text)
				failed = errorMarker.MatchString(text)
			}
			if processExit.MatchString(text) {
				killed = false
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

// matchInto marks every signature the line matches, killedStep included.
func (t Table) matchInto(matched []bool, line string) {
	for i, s := range t.Signatures {
		if matched[i] {
			continue
		}
		for _, a := range s.alternatives {
			if matchAll(a.all, line) && !matchAny(a.none, line) {
				matched[i] = true
				break
			}
		}
	}
}
