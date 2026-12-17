// Package checkretry classifies a required check that failed on
// infrastructure and requests its one bounded re-run (issue #1358,
// docs/operations/merge-controller.md#infrastructure-retry).
//
// It is deterministic: a versioned table of infrastructure signatures
// (signatures.json, data reviewed like code) is matched line by line against
// a bounded read of the failed job's log. No model is involved, and no log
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
// read (the head of the log: an image pull or an artifact download fails
// before the tests run); MaxLineBytes is the longest line matched (a longer
// line is matched on its first MaxLineBytes).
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
// pattern of one alternative matches the line.
type Signature struct {
	ID           string
	alternatives [][]*regexp.Regexp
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
			AnyOf       []struct {
				AllOf []string `json:"allOf"`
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
		sig := Signature{ID: s.ID}
		for _, alternative := range s.AnyOf {
			if len(alternative.AllOf) == 0 || len(alternative.AllOf) > maxPatterns {
				return Table{}, ErrTable
			}
			compiled := []*regexp.Regexp{}
			for _, pattern := range alternative.AllOf {
				if pattern == "" || len(pattern) > maxPattern {
					return Table{}, ErrTable
				}
				re, e := regexp.Compile(pattern)
				if e != nil || re.MatchString("") {
					return Table{}, ErrTable
				}
				compiled = append(compiled, re)
			}
			sig.alternatives = append(sig.alternatives, compiled)
		}
		t.Signatures = append(t.Signatures, sig)
	}
	return t, nil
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
func (t Table) MatchLine(line string) string {
	for _, s := range t.Signatures {
		for _, alternative := range s.alternatives {
			all := true
			for _, re := range alternative {
				if !re.MatchString(line) {
					all = false
					break
				}
			}
			if all {
				return s.ID
			}
		}
	}
	return ""
}

// Scan matches a log line by line, reading at most limit bytes, and returns
// the ID of the first signature a line matches, or "" for none. A line
// longer than MaxLineBytes is matched on its first MaxLineBytes. Only the
// error of the reader is returned; the log is never kept or returned.
func (t Table) Scan(r io.Reader, limit int64) (string, error) {
	reader := bufio.NewReaderSize(io.LimitReader(r, limit), MaxLineBytes)
	line := make([]byte, 0, MaxLineBytes)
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
			if id := t.MatchLine(string(line)); id != "" {
				return id, nil
			}
		}
		line = line[:0]
		if e == io.EOF {
			return "", nil
		}
		if e != nil {
			return "", e
		}
	}
}
