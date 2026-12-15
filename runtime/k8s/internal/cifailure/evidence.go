package cifailure

import (
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"strings"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/failuresummary"
)

// Bounds of the evidence. The encoded evidence has the verification failure
// summary's bound (failuresummary.MaxEncodedBytes); a title has a compiler
// message's bound and an annotation message or a check-run summary a test
// failure message's (failuresummary.MaxMessage, MaxTestMessage and
// MaxTestMessageLines).
const (
	// MaxChecks bounds the failing required checks one round considers.
	MaxChecks = 5
	// MaxAnnotations bounds the annotations kept per check, as many as the
	// failing tests of a verification failure summary.
	MaxAnnotations = failuresummary.MaxFailingTests
	// MaxAnnotationsRead bounds the annotations read per check run (one
	// page of the forge's annotation list).
	MaxAnnotationsRead = 50
	// MaxEncodedBytes bounds the encoding/json form of the evidence.
	MaxEncodedBytes = failuresummary.MaxEncodedBytes
	// maxRawText bounds one raw forge text field before any processing.
	maxRawText = 64 * 1024
	maxName    = 256
	// ItemPrefix starts the ID of a CI-failure repair item. Review thread
	// IDs start with PRRT_, so the two kinds never collide.
	ItemPrefix = "CHECK_"
)

var (
	ErrEvidence = errors.New("ci failure evidence refused")
	// sourcePath is a clean relative path, as a verification failure
	// summary location's.
	sourcePath = regexp.MustCompile(`^[A-Za-z0-9_.-]+(/[A-Za-z0-9_.-]+)*$`)
	itemID     = regexp.MustCompile(`^` + ItemPrefix + `[a-f0-9]{24}$`)
)

// concluded is the closed set of check run conclusions the merge gate counts
// as a failed required check (mergegate concludedFailure).
var concluded = map[string]bool{"failure": true, "timed_out": true, "action_required": true, "startup_failure": true}

// RawAnnotation is one check-run annotation as the forge reports it
// (GET /repos/{owner}/{repo}/check-runs/{id}/annotations): untrusted.
type RawAnnotation struct {
	Path      string
	StartLine int
	Level     string
	Title     string
	Message   string
}

// RawCheck is one failed required check as the forge reports it: the
// required check name, the newest failed run's conclusion, its output
// summary and its annotations (at most MaxAnnotationsRead, Total being the
// forge's annotations_count). Everything but Name is untrusted; Name is the
// reviewed merge policy's required check context.
type RawCheck struct {
	Name        string
	Conclusion  string
	Summary     string
	Annotations []RawAnnotation
	Total       int
}

// Annotation is one bounded, sanitized annotation.
type Annotation struct {
	Level   string `json:"level"`
	Path    string `json:"path,omitempty"`
	Line    int    `json:"line,omitempty"`
	Title   string `json:"title,omitempty"`
	Message string `json:"message,omitempty"`
}

// Check is one failed required check's bounded, sanitized evidence.
type Check struct {
	Name        string       `json:"name"`
	Conclusion  string       `json:"conclusion"`
	Summary     string       `json:"summary,omitempty"`
	Annotations []Annotation `json:"annotations"`
}

// Evidence is the bounded, sanitized evidence of one round. Truncated
// reports that a check, an annotation or a text was dropped or cut.
type Evidence struct {
	Checks    []Check `json:"checks"`
	Truncated bool    `json:"truncated"`
}

// Counts reports how much structured evidence the checks carry, for the
// bounded log line: annotations kept and checks with a summary.
func (e Evidence) Counts() (annotations, summaries int) {
	for _, c := range e.Checks {
		annotations += len(c.Annotations)
		if c.Summary != "" {
			summaries++
		}
	}
	return
}

// terminalEscape is a terminal control sequence (CSI, OSC or a two-byte
// escape), as the verification failure summary removes it
// (repositorytests), so "\x1b[31m" leaves nothing behind.
var terminalEscape = regexp.MustCompile("\x1b(?:\\[[0-?]*[ -/]*[@-~]|\\][^\x07\x1b]*(?:\x07|\x1b\\\\)?|[@-Z\\\\-_])")

// clean reduces one untrusted forge text: terminal escapes are removed,
// externalreview.Sanitize removes markup and invisible characters, then a
// failure summary cleaner keeps a bounded printable ASCII form. A line
// (title) is rewritten rather than dropped when it holds non-ASCII text
// (CleanTestMessage, first line, cut to failuresummary.MaxMessage). A text
// the secret scanner would rewrite is dropped, checked on the text as
// reported, with white space collapsed, as sanitized and as kept, so a cut
// can neither hide a secret from the check (a token cut below the
// scanner's threshold) nor keep part of one. A text over maxRawText is
// dropped alone. cut reports a drop or a cut.
func clean(raw string, line bool) (string, bool) {
	if raw == "" {
		return "", false
	}
	if len(raw) > maxRawText {
		return "", true
	}
	raw = terminalEscape.ReplaceAllString(raw, "")
	text, e := externalreview.Sanitize(raw)
	if errors.Is(e, externalreview.ErrEmpty) {
		return "", false
	}
	if e != nil {
		return "", true
	}
	kept, cut := failuresummary.CleanTestMessage(text)
	if line && kept != "" {
		first, _, more := strings.Cut(kept, "\n")
		first = strings.Join(strings.Fields(first), " ")
		if len(first) > failuresummary.MaxMessage {
			first, cut = strings.TrimRight(first[:failuresummary.MaxMessage], " "), true
		}
		kept, cut = first, cut || more
	}
	if kept == "" {
		return "", cut
	}
	for _, v := range []string{raw, strings.Join(strings.Fields(raw), " "), text, strings.Join(strings.Fields(text), " "), kept} {
		if failuresummary.CredentialShaped(v) {
			return "", true
		}
	}
	return kept, cut
}

// Build reduces the forge's failed required checks to bounded evidence. It
// refuses an empty or malformed list (no check, a repeated or empty name,
// a conclusion the gate does not count as failed); checks beyond MaxChecks,
// annotations beyond MaxAnnotations, notice annotations and texts that do
// not survive cleaning are dropped. The result fits MaxEncodedBytes; check
// names that alone exceed it are refused.
func Build(raw []RawCheck) (Evidence, error) {
	if len(raw) == 0 || len(raw) > 16 {
		return Evidence{}, ErrEvidence
	}
	out := Evidence{Checks: []Check{}}
	seen, cleaned := map[string]bool{}, map[string]bool{}
	for _, r := range raw {
		if r.Name == "" || len(r.Name) > maxName || seen[r.Name] || !concluded[r.Conclusion] || r.Total < len(r.Annotations) || len(r.Annotations) > MaxAnnotationsRead {
			return Evidence{}, ErrEvidence
		}
		seen[r.Name] = true
		if len(out.Checks) == MaxChecks {
			out.Truncated = true
			continue
		}
		name, cut := clean(r.Name, true)
		if name == "" {
			// The required check name is the reviewed policy's; one that
			// does not survive cleaning is still named, by a placeholder.
			name, cut = "required check", true
		}
		out.Truncated = out.Truncated || cut
		if cleaned[name] {
			// Two names that clean to one would share an item ID.
			out.Truncated = true
			continue
		}
		cleaned[name] = true
		c := Check{Name: name, Conclusion: r.Conclusion, Annotations: []Annotation{}}
		c.Summary, cut = clean(r.Summary, false)
		out.Truncated = out.Truncated || cut || r.Total > len(r.Annotations)
		for _, a := range r.Annotations {
			if a.Level != "failure" && a.Level != "warning" {
				continue
			}
			if len(c.Annotations) == MaxAnnotations {
				out.Truncated = true
				break
			}
			if len(a.Path) > maxRawText || len(a.Title) > maxRawText || len(a.Message) > maxRawText {
				out.Truncated = true
				continue
			}
			kept := Annotation{Level: a.Level}
			if validPath(a.Path) && !failuresummary.CredentialShaped(a.Path) {
				kept.Path = a.Path
				if a.StartLine >= 1 && a.StartLine <= failuresummary.MaxSourceLine {
					kept.Line = a.StartLine
				}
			} else if a.Path != "" {
				out.Truncated = true
			}
			kept.Title, cut = clean(a.Title, true)
			out.Truncated = out.Truncated || cut
			kept.Message, cut = clean(a.Message, false)
			out.Truncated = out.Truncated || cut
			c.Annotations = append(c.Annotations, kept)
		}
		out.Checks = append(out.Checks, c)
	}
	out = fit(out)
	// fit never drops a name; names that alone exceed the bound are
	// refused rather than returned oversized.
	if encodedSize(out) > MaxEncodedBytes {
		return Evidence{}, ErrEvidence
	}
	return out, nil
}

func validPath(p string) bool {
	if p == "" || len(p) > failuresummary.MaxName || !sourcePath.MatchString(p) {
		return false
	}
	for _, part := range strings.Split(p, "/") {
		if part == "." || part == ".." {
			return false
		}
	}
	return true
}

func encodedSize(e Evidence) int {
	raw, err := json.Marshal(e)
	if err != nil {
		return MaxEncodedBytes + 1
	}
	return len(raw)
}

// fit drops annotation messages, then summaries, then annotations, last
// first, until the evidence encodes within MaxEncodedBytes. It never drops
// a check name. It copies what it changes.
func fit(e Evidence) Evidence {
	if encodedSize(e) <= MaxEncodedBytes {
		return e
	}
	checks := make([]Check, len(e.Checks))
	for i, c := range e.Checks {
		c.Annotations = append([]Annotation{}, c.Annotations...)
		checks[i] = c
	}
	e.Checks, e.Truncated = checks, true
	for i := len(e.Checks) - 1; i >= 0; i-- {
		for j := len(e.Checks[i].Annotations) - 1; j >= 0 && encodedSize(e) > MaxEncodedBytes; j-- {
			e.Checks[i].Annotations[j].Message = ""
		}
	}
	for i := len(e.Checks) - 1; i >= 0 && encodedSize(e) > MaxEncodedBytes; i-- {
		e.Checks[i].Summary = ""
	}
	for i := len(e.Checks) - 1; i >= 0; i-- {
		for len(e.Checks[i].Annotations) > 0 && encodedSize(e) > MaxEncodedBytes {
			e.Checks[i].Annotations = e.Checks[i].Annotations[:len(e.Checks[i].Annotations)-1]
		}
	}
	return e
}

// ItemID is the stable repair item ID of a failed required check: the
// prefix and the first 24 hex digits of the digest of its name.
func ItemID(name string) string {
	return ItemPrefix + authority.Digest([]byte(name))[:24]
}

// ValidItemID reports whether id is a CI-failure repair item ID.
func ValidItemID(id string) bool { return itemID.MatchString(id) }

// Items renders the evidence as repair items, one per failed check, in the
// external review item shape the repair lineage, derivation and fence bind
// (externalreview.Item): Thread is the check's ItemID, Path and Line the
// first annotation's that names a source location, and Text a fixed-layout
// rendering of the check's evidence passed once more through
// externalreview.Sanitize. The text stays untrusted: it is only ever
// JSON-encoded inside a fence.
func Items(e Evidence) ([]externalreview.Item, error) {
	if len(e.Checks) == 0 || len(e.Checks) > MaxChecks || encodedSize(e) > MaxEncodedBytes {
		return nil, ErrEvidence
	}
	items := []externalreview.Item{}
	ids := map[string]bool{}
	for _, c := range e.Checks {
		if ids[ItemID(c.Name)] {
			return nil, ErrEvidence
		}
		ids[ItemID(c.Name)] = true
		var b strings.Builder
		b.WriteString("Required check " + strconv.Quote(c.Name) + " concluded " + strconv.Quote(c.Conclusion) + " on the pull request head.\n")
		if c.Summary != "" {
			b.WriteString("Check run summary:\n" + c.Summary + "\n")
		} else {
			b.WriteString("Check run summary: none.\n")
		}
		if len(c.Annotations) == 0 {
			b.WriteString("Annotations: none.\n")
		} else {
			b.WriteString("Annotations:\n")
		}
		item := externalreview.Item{Thread: ItemID(c.Name)}
		for _, a := range c.Annotations {
			b.WriteString("- " + a.Level)
			if a.Path != "" {
				b.WriteString(" " + a.Path)
				if a.Line > 0 {
					b.WriteString(":" + strconv.Itoa(a.Line))
				}
				// The runner's own annotations point at the workflow
				// directory, not at a source location.
				if item.Path == "" && a.Path != ".github" {
					item.Path, item.Line = a.Path, a.Line
				}
			}
			if a.Title != "" {
				b.WriteString(" " + a.Title)
			}
			if a.Message != "" {
				b.WriteString(": " + strings.ReplaceAll(a.Message, "\n", " / "))
			}
			b.WriteString("\n")
		}
		text, err := externalreview.Sanitize(b.String())
		if err != nil {
			return nil, ErrEvidence
		}
		item.Text = text
		items = append(items, item)
	}
	if _, err := externalreview.EncodeItems(items); err != nil {
		return nil, ErrEvidence
	}
	return items, nil
}
