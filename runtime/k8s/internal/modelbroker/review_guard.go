package modelbroker

import (
	"encoding/json"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/reviewresult"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

const reviewObservationVersion = reviewresult.ObservationVersion

var reviewToolID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// ReviewObservation contains controller-derived facts, never source arguments.
type ReviewObservation = reviewresult.Observation

func reviewPath(value string, glob, root bool) bool {
	if value == "." {
		return root
	}
	if value == "" || len(value) > 512 || !utf8.ValidString(value) || path.IsAbs(value) || strings.HasPrefix(value, "-") || strings.ContainsAny(value, "\\~:!{}()") || strings.IndexFunc(value, unicode.IsControl) >= 0 {
		return false
	}
	for _, part := range strings.Split(value, "/") {
		if part == "" || part == "." || part == ".." || part == ".git" {
			return false
		}
	}
	return glob || !strings.ContainsAny(value, "*?[]")
}
func reviewArguments(name, arguments string) bool {
	if len(arguments) == 0 || len(arguments) > 2048 || !utf8.ValidString(arguments) {
		return false
	}
	var fields map[string]json.RawMessage
	if authority.DecodeStrict([]byte(arguments), &fields) != nil || fields == nil {
		return false
	}
	stringField := func(key string) string {
		var v string
		if authority.DecodeStrict(fields[key], &v) != nil {
			return ""
		}
		return v
	}
	switch name {
	case "read_file", "code_query", "list_dir":
		p := stringField("path")
		if name == "list_dir" && fields["path"] == nil {
			p = "."
		}
		if !reviewPath(p, false, name == "list_dir") {
			return false
		}
		for key, v := range fields {
			if key == "path" {
				continue
			}
			if name != "read_file" || (key != "offset" && key != "limit") {
				return false
			}
			var n int
			if authority.DecodeStrict(v, &n) != nil || n < 1 || n > 100000 {
				return false
			}
		}
	case "search_text":
		pattern := stringField("pattern")
		if pattern == "" || len(pattern) > 512 || strings.IndexFunc(pattern, unicode.IsControl) >= 0 {
			return false
		}
		// Regex execution is unnecessary for this bounded recipe and can consume
		// unbounded CPU in SCC's JS engine. Literal search only.
		if raw, ok := fields["regex"]; ok {
			var value bool
			if authority.DecodeStrict(raw, &value) != nil || value || string(raw) == "null" {
				return false
			}
		}
		_, hasPath := fields["path"]
		_, hasGlob := fields["glob"]
		if hasPath == hasGlob {
			return false
		}
		key := "path"
		if hasGlob {
			key = "glob"
		}
		if !reviewPath(stringField(key), true, false) {
			return false
		}
		for key := range fields {
			if key != "pattern" && key != "path" && key != "glob" && key != "regex" {
				return false
			}
		}
	default:
		return false
	}
	return true
}

// ObserveReviewResponse accepts one complete assistant choice, either bounded
// read-only tools OR an explicit final verdict. Unknown message/choice fields,
// legacy function calls, ambiguous JSON and truncated completions fail closed.
func ObserveReviewResponse(raw []byte, model string) (ReviewObservation, error) {
	o, _, err := observeReviewResponse(raw, model)
	return o, err
}

// observeReviewResponse is ObserveReviewResponse that also reports whether a
// refusal broke only the answer format: one complete, well-formed assistant
// choice that finished with text and no tool calls, whose text is not a valid
// verdict (a reviewresult.VerdictRefusals rule). Every other refusal
// (envelope, model, truncation, tools) is not. A refusal's error is a
// ResponseRefusal naming its rule; it matches ErrRejected.
func observeReviewResponse(raw []byte, model string) (ReviewObservation, bool, error) {
	o, rule := observeReviewChoice(raw, model)
	if rule != "" {
		return ReviewObservation{}, slices.Contains(reviewresult.VerdictRefusals, rule), ResponseRefusal(rule)
	}
	return o, false, nil
}

// ResponseRefusal is the error of a review answer the response policy
// refused: the rule that refused it, one of ResponseRefusals. It names the
// rule only, never the answer, and matches ErrRejected.
type ResponseRefusal string

func (r ResponseRefusal) Error() string { return "review answer refused: " + string(r) }

// Is makes a refusal an ErrRejected, as every refusal was before it was named.
func (r ResponseRefusal) Is(target error) bool { return target == ErrRejected }

// Rules of the review response policy (ResponseRefusals). The answer rules
// are observeReviewChoice's, the verdict rules reviewresult.VerdictRefusals,
// and the turn rules DeliverReview's.
const (
	// RefusalEnvelope: not one bounded, valid UTF-8, strict JSON chat
	// completion with one assistant choice at index 0, or a text answer whose
	// content is null.
	RefusalEnvelope = "envelope"
	// RefusalServedModel: the served model is not the signed profile's.
	RefusalServedModel = "served-model"
	// RefusalFinishReason: tool calls without finish_reason tool_calls, or a
	// text answer without stop (a truncated answer included).
	RefusalFinishReason = "finish-reason"
	// RefusalToolCount: more than 4 tool calls in one answer.
	RefusalToolCount = "tool-count"
	// RefusalToolText: text beside tool calls that is 4,000 bytes or longer,
	// holds NUL or CR, or contains "verdict:".
	RefusalToolText = "tool-text"
	// RefusalToolID: an invalid or repeated tool call ID, or a type other
	// than function.
	RefusalToolID = "tool-id"
	// RefusalToolOutsideSurface: a tool other than the review's read tools.
	RefusalToolOutsideSurface = "tool-outside-surface"
	// RefusalToolArguments: arguments the read tool's rules refuse
	// (reviewArguments).
	RefusalToolArguments = "tool-arguments"
	// RefusalFencedVerdictToolFinal: a verdict holding a code fence on SCC's
	// tool-final turn, which SCC refuses.
	RefusalFencedVerdictToolFinal = "fenced-verdict-tool-final"
	// RefusalVerdictOnFirstTurn: a verdict on the review's first turn, which
	// must read the candidate.
	RefusalVerdictOnFirstTurn = "verdict-on-first-turn"
	// RefusalReaskApproval: a re-asked approval after a refused answer that
	// was not unambiguously an approval.
	RefusalReaskApproval = "reask-approval"
	// RefusalReaskRequest: the re-ask request could not be built, or the
	// signed profile's request limits refuse it.
	RefusalReaskRequest = "reask-request"
	// RefusalForcedRequest: the forced verdict request could not be built.
	RefusalForcedRequest = "forced-request"
	// RefusalObservationEncoding: the accepted answer's observation could not
	// be encoded.
	RefusalObservationEncoding = "observation-encoding"
)

// ResponseRefusals is the closed set of rules a response-policy stop names
// (store.ReviewResponsePolicyReasons, prefixed "response-policy-").
var ResponseRefusals = append([]string{RefusalEnvelope, RefusalServedModel, RefusalFinishReason, RefusalToolCount, RefusalToolText, RefusalToolID, RefusalToolOutsideSurface, RefusalToolArguments},
	append(slices.Clone(reviewresult.VerdictRefusals), RefusalFencedVerdictToolFinal, RefusalVerdictOnFirstTurn, RefusalReaskApproval, RefusalReaskRequest, RefusalForcedRequest, RefusalObservationEncoding)...)

// reviewReadTools are the tools a review answer may propose (reviewArguments).
var reviewReadTools = []string{"read_file", "list_dir", "search_text", "code_query"}

// observeReviewChoice returns the observation of an accepted answer and "",
// or the rule (one of ResponseRefusals) that refuses it. The rules are tried
// in a fixed order, so the first one that fails names the refusal.
func observeReviewChoice(raw []byte, model string) (ReviewObservation, string) {
	refuse := func(rule string) (ReviewObservation, string) { return ReviewObservation{}, rule }
	if len(raw) < 1 || len(raw) > 32768 || !utf8.Valid(raw) || model == "" {
		return refuse(RefusalEnvelope)
	}
	var fields map[string]json.RawMessage
	if authority.DecodeStrict(raw, &fields) != nil || fields == nil {
		return refuse(RefusalEnvelope)
	}
	var served string
	if authority.DecodeStrict(fields["model"], &served) != nil || served != model {
		return refuse(RefusalServedModel)
	}
	var choices []struct {
		Index   *int   `json:"index"`
		Finish  string `json:"finish_reason"`
		Message struct {
			Role    string  `json:"role"`
			Content *string `json:"content"`
			Tools   []struct {
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"message"`
	}
	if authority.DecodeStrict(fields["choices"], &choices) != nil || len(choices) != 1 || choices[0].Index == nil || *choices[0].Index != 0 || choices[0].Message.Role != "assistant" {
		return refuse(RefusalEnvelope)
	}
	c := choices[0]
	o := ReviewObservation{Version: reviewObservationVersion, Tools: map[string]int{}}
	if len(c.Message.Tools) > 0 {
		if c.Finish != "tool_calls" {
			return refuse(RefusalFinishReason)
		}
		if len(c.Message.Tools) > 4 {
			return refuse(RefusalToolCount)
		}
		// Standard chat completions may include a short explanation alongside
		// read-only tools. It is not a verdict and confers no authority.
		if c.Message.Content != nil {
			text := *c.Message.Content
			if len(text) >= 4000 || strings.ContainsAny(text, "\x00\r") || strings.Contains(strings.ToLower(text), "verdict:") {
				return refuse(RefusalToolText)
			}
		}
		seen := map[string]bool{}
		for _, tool := range c.Message.Tools {
			if !reviewToolID.MatchString(tool.ID) || seen[tool.ID] || tool.Type != "function" {
				return refuse(RefusalToolID)
			}
			if !slices.Contains(reviewReadTools, tool.Function.Name) {
				return refuse(RefusalToolOutsideSurface)
			}
			if !reviewArguments(tool.Function.Name, tool.Function.Arguments) {
				return refuse(RefusalToolArguments)
			}
			seen[tool.ID] = true
			o.Tools[tool.Function.Name]++
		}
	} else {
		if c.Finish != "stop" {
			return refuse(RefusalFinishReason)
		}
		if c.Message.Content == nil {
			return refuse(RefusalEnvelope)
		}
		verdict, rule := reviewresult.VerdictRefusal(*c.Message.Content)
		if rule != "" {
			return refuse(rule)
		}
		o.Verdict = verdict
		o.FinalSHA256 = authority.Digest([]byte(*c.Message.Content))
	}
	return o, ""
}

// MatchReviewSummary compares untrusted SCC output to independently committed
// provider observations, read using the active review claim. This is a binding
// check, not publication authority or proof of semantic review quality.
func MatchReviewSummary(summary reviewresult.Result, evidence []store.ReviewModelEvidence) error {
	if len(evidence) < 2 || len(evidence) > 8 || summary.Iterations != len(evidence) {
		return ErrRejected
	}
	observations := make([]reviewresult.Observation, 0, len(evidence))
	for i, item := range evidence {
		var o reviewresult.Observation
		if item.Sequence != i+1 || item.InputBytes < 1 || item.OutputBytes < 1 || !reviewDigest(item.RequestDigest) || !reviewDigest(item.ResponseDigest) || authority.DecodeStrict(item.Observation, &o) != nil {
			return ErrRejected
		}
		observations = append(observations, o)
	}
	if reviewresult.MatchObservations(summary, observations) != nil {
		return ErrRejected
	}
	return nil
}

func reviewDigest(v string) bool {
	if len(v) != 64 {
		return false
	}
	for _, c := range v {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}
