// Package reviewresult validates untrusted SCC reviewer output. A valid result
// is advisory: only a separate controller with durable authority and independently
// bound model-call evidence may authorize publication.
package reviewresult

import (
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
)

const MaxBytes = 64 * 1024

var ErrInvalid = errors.New("review summary rejected")

type Result struct {
	Verdict      string
	FinalMessage string
	Iterations   int
	ReadCalls    int
	// FinalSHA256 is SCC's digest of the final message before its secret
	// redaction rewrote FinalMessage, when SCC reports one.
	FinalSHA256 string
}

// WithheldFeedback replaces a request for changes whose text could not be
// bound to the provider response. It is ai-sdlc's own fixed text: repair
// receives only the provider's verdict, never unbound reviewer text.
const WithheldFeedback = "The independent reviewer requested changes, but its text could not be bound to the provider response, so only the request for changes is forwarded.\nVERDICT: request_changes"

// BoundFinalSHA256 is the digest a provider observation must match. SCC's
// reported pre-redaction digest is accepted for an approval, which carries no
// text into any later stage, and for the fixed WithheldFeedback, which carries
// none of the reviewer's text. In both cases the verdict is still the
// provider's. Any other request for changes must bind its exact text, because
// repair forwards it to the generator.
func (r Result) BoundFinalSHA256() string {
	if r.FinalSHA256 != "" && (r.Verdict == "approve" || (r.Verdict == "request_changes" && r.FinalMessage == WithheldFeedback)) {
		return r.FinalSHA256
	}
	return authority.Digest([]byte(r.FinalMessage))
}

// WithholdUnboundFeedback replaces the text of a request for changes that
// differs from SCC's pre-redaction digest (for example after secret
// redaction) with WithheldFeedback. The binding then still requires the
// provider digest and verdict.
func (r Result) WithholdUnboundFeedback() Result {
	if r.Verdict == "request_changes" && r.FinalSHA256 != "" && authority.Digest([]byte(r.FinalMessage)) != r.FinalSHA256 {
		r.FinalMessage = WithheldFeedback
	}
	return r
}

// Parse requires a single completed reviewer phase on the expected model, no
// rework or fallback, only read tools, and one unambiguous terminal verdict.
// Summary bytes can never substitute for trusted model response evidence.
func Parse(raw []byte, model string, maxSteps int) (Result, error) {
	if len(raw) == 0 || len(raw) > MaxBytes || !utf8.Valid(raw) || model == "" || maxSteps < 1 || maxSteps > 8 {
		return Result{}, ErrInvalid
	}
	var fields map[string]json.RawMessage
	if authority.DecodeStrict(raw, &fields) != nil || fields == nil {
		return Result{}, ErrInvalid
	}
	// SCC includes telemetry fields that do not grant authority. Parse only the
	// exact required names; duplicate/case-ambiguous keys were rejected above.
	get := func(name string, out any) bool {
		v, ok := fields[name]
		return ok && string(v) != "null" && authority.DecodeStrict(v, out) == nil
	}
	var version, steps, calls int
	var success bool
	var servedModel, reason, message string
	var review struct {
		Verdict   string `json:"verdict"`
		Explicit  *bool  `json:"explicit"`
		FixRounds *int   `json:"fix_rounds"`
		MaxFixes  *int   `json:"max_fixes"`
	}
	var phases []struct {
		Role       string `json:"role"`
		Provider   string `json:"provider"`
		Model      string `json:"model"`
		Iterations int    `json:"iterations"`
	}
	var counts map[string]int
	if !get("v", &version) || version != 1 || !get("success", &success) || success || !get("model", &servedModel) || servedModel != model || !get("exit_reason", &reason) || reason != "no_changes" || !get("iterations", &steps) || steps < 1 || steps > maxSteps || !get("tool_calls_total", &calls) || calls < 1 || calls > 32 || !get("tool_calls", &counts) || counts == nil || !get("review", &review) || review.Explicit == nil || !*review.Explicit || review.FixRounds == nil || *review.FixRounds != 0 || review.MaxFixes == nil || *review.MaxFixes != 0 || !get("phases", &phases) || len(phases) != 1 || phases[0].Role != "reviewer" || phases[0].Model != model || phases[0].Provider != "custom" || phases[0].Iterations != steps || !get("final_message", &message) || len(message) == 0 || len(message) >= 4000 {
		return Result{}, ErrInvalid
	}
	if v, ok := fields["error"]; !ok || string(v) != "null" {
		return Result{}, ErrInvalid
	}
	if _, ok := fields["role_fallback"]; ok {
		var fallbacks []string
		if !get("role_fallback", &fallbacks) || len(fallbacks) != 0 {
			return Result{}, ErrInvalid
		}
	}
	total := 0
	for tool, count := range counts {
		switch tool {
		case "read_file", "list_dir", "search_text", "code_query":
		default:
			return Result{}, ErrInvalid
		}
		if count < 1 || count > 32 {
			return Result{}, ErrInvalid
		}
		total += count
	}
	if total != calls {
		return Result{}, ErrInvalid
	}
	verdict, err := Verdict(message)
	if err != nil || verdict != review.Verdict {
		return Result{}, ErrInvalid
	}
	// Optional, from SCC versions that bind the unredacted final message.
	finalSHA256 := ""
	if _, ok := fields["final_message_sha256"]; ok {
		if !get("final_message_sha256", &finalSHA256) || !sha256Hex.MatchString(finalSHA256) {
			return Result{}, ErrInvalid
		}
	}
	return Result{Verdict: verdict, FinalMessage: message, Iterations: steps, ReadCalls: calls, FinalSHA256: finalSHA256}, nil
}

// sha256Hex is a lowercase hex SHA-256 digest.
var sha256Hex = regexp.MustCompile(`^[a-f0-9]{64}$`)

// verdictMarker matches SCC's reviewer marker syntax, so any second marker
// such as "Verdict = request_changes" is refused, not just "verdict:".
var verdictMarker = regexp.MustCompile(`(?i)\bverdict\s*[:=]`)

// htmlBlock is a raw HTML opener, which Markdown may render as a block that
// swallows the rest of the review.
var htmlBlock = regexp.MustCompile(`^ {0,3}<`)

// Verdict intentionally rejects SCC's prose/last-marker fallback, quoted
// markers, multiple verdicts, unbalanced or inline code fences and truncated
// final messages. A review may quote code in fenced blocks: the single
// "verdict:" occurrence must still be the exact last line, outside any block.
func Verdict(message string) (string, error) {
	verdict, refusal := VerdictRefusal(message)
	if refusal != "" {
		return "", ErrInvalid
	}
	return verdict, nil
}

// Verdict refusal rules (VerdictRefusals): the first rule, in this order,
// that refuses a final message. They name the rule, never the message:
// empty or 4,000 bytes or more; invalid UTF-8, NUL or CR; unbalanced,
// indented, inline or decorated code fences; not exactly one "verdict:" and
// one verdict marker; a raw HTML block line; a last line that is not exactly
// a verdict line.
const (
	VerdictLength           = "verdict-length"
	VerdictControlCharacter = "verdict-control-character"
	VerdictFence            = "verdict-fence"
	VerdictMarkerCount      = "verdict-marker-count"
	VerdictHTML             = "verdict-html"
	VerdictLastLine         = "verdict-last-line"
)

// VerdictRefusals is the closed set of rules VerdictRefusal names.
var VerdictRefusals = []string{VerdictLength, VerdictControlCharacter, VerdictFence, VerdictMarkerCount, VerdictHTML, VerdictLastLine}

// VerdictRefusal is Verdict that names the rule refusing message (one of
// VerdictRefusals), or returns the verdict and "" when it accepts it. It is
// the only implementation of the verdict rules: Verdict accepts exactly the
// messages it accepts.
func VerdictRefusal(message string) (string, string) {
	switch {
	case len(message) == 0 || len(message) >= 4000:
		return "", VerdictLength
	case !utf8.ValidString(message) || strings.ContainsAny(message, "\x00\r"):
		return "", VerdictControlCharacter
	case !balancedFences(message):
		return "", VerdictFence
	case strings.Count(strings.ToLower(message), "verdict:") != 1 || len(verdictMarker.FindAllStringIndex(message, -1)) != 1:
		return "", VerdictMarkerCount
	}
	lines := strings.Split(strings.TrimSpace(message), "\n")
	last := lines[len(lines)-1]
	// No raw HTML block may hide the verdict line when the review is
	// rendered as Markdown (an unclosed comment, <pre> or <script>).
	for _, line := range lines {
		if htmlBlock.MatchString(line) {
			return "", VerdictHTML
		}
	}
	for _, verdict := range []string{"approve", "request_changes"} {
		if last == "VERDICT: "+verdict {
			return verdict, ""
		}
	}
	return "", VerdictLastLine
}

// balancedFences accepts code fences only as whole fence lines that open and
// close in pairs of the same marker, so the closing verdict line can never be
// inside, or be mistaken for part of, a quoted block. A fence line starts at
// column 0, uses exactly three marker characters and has no trailing
// whitespace of any kind; the closing line is the bare marker. Anything else
// carrying a marker (indented, longer runs, inline) is refused, so Markdown
// rendering cannot disagree about where a block ends.
func balancedFences(message string) bool {
	open := ""
	for _, line := range strings.Split(message, "\n") {
		marker := ""
		for _, m := range []string{"```", "~~~"} {
			if strings.HasPrefix(line, m) {
				marker = m
			}
		}
		if marker == "" {
			if strings.Contains(line, "```") || strings.Contains(line, "~~~") {
				return false
			}
			continue
		}
		rest := line[3:]
		if strings.ContainsAny(rest, "`~") || line != strings.TrimRightFunc(line, unicode.IsSpace) {
			return false
		}
		switch {
		case open == "":
			open = marker
		case open == marker && rest == "":
			open = ""
		default:
			return false
		}
	}
	return open == ""
}
