package reviewresult

import (
	"strings"
	"unicode"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
)

// CriterionConflictLine is the fixed line a reviewer writes, immediately
// before its "VERDICT: request_changes" line, when the issue's acceptance
// criteria contradict each other or one cannot be satisfied under the
// project's verification as worded (issue #1022). SCC knows only the two
// verdicts approve and request_changes, so the marker travels inside a
// request for changes and the controller derives the criterion-conflict
// verdict from it (Result.CriterionConflict).
const CriterionConflictLine = "CRITERION-CONFLICT"

// CriterionConflict is the controller's verdict, and the review run's stop
// reason (store.ReviewCriterionConflict), for a request for changes that
// marks a criterion conflict.
const CriterionConflict = "criterion-conflict"

// CriterionConflict reports whether the result is a request for changes
// that marks a criterion conflict. It holds only when all of these hold:
//
//   - the verdict is request_changes;
//   - the final message is the exact text the provider observation binds:
//     not WithheldFeedback, and equal to SCC's pre-redaction digest when SCC
//     reports one (the controller withholds any other text first, see
//     WithholdUnboundFeedback);
//   - the message is in the strict marker form (strictMarker): at least one
//     non-empty explanation line, then exactly CriterionConflictLine as the
//     last non-empty line before the verdict line, and no other marker line
//     anywhere, after trimming spaces and markdown marks, so a quoted or
//     repeated marker never decides.
//
// Anything else is an ordinary request for changes, which keeps the review
// repair path: a malformed or unexplained marker spends a repair, never
// skips one.
func (r Result) CriterionConflict() bool {
	digest := authority.Digest([]byte(r.FinalMessage))
	if r.Verdict != "request_changes" || r.FinalMessage == WithheldFeedback || (r.FinalSHA256 != "" && r.FinalSHA256 != digest) || digest != r.BoundFinalSHA256() {
		return false
	}
	return strictMarker(r.FinalMessage, "VERDICT: request_changes")
}

// MarksCriterionConflict reports whether an approval's message carries the
// marker as its last non-empty line before "VERDICT: approve", exactly
// CriterionConflictLine apart from surrounding whitespace. The controller
// refuses such an approval: a reviewer that judged a criterion
// unsatisfiable cannot also approve the candidate. Unlike CriterionConflict
// it needs no explanation and tolerates other marker lines before it (a
// quoted marker as well never lets the approval through). A marker
// mentioned any other way, for example a "## Criterion-conflict" heading
// followed by "None.", is ignored, so a sound approval is never lost to a
// heading.
func MarksCriterionConflict(message string) bool {
	_, marker := markerBeforeVerdict(message, "VERDICT: approve")
	return marker >= 0
}

// markerBeforeVerdict splits message into lines and returns them with the
// index of the marker: the last non-empty line before the final verdict
// line, when that line is exactly CriterionConflictLine apart from
// surrounding whitespace. The index is -1 otherwise.
func markerBeforeVerdict(message, verdict string) ([]string, int) {
	lines := strings.Split(strings.TrimSpace(message), "\n")
	if lines[len(lines)-1] != verdict {
		return lines, -1
	}
	marker := len(lines) - 2
	for marker >= 0 && strings.TrimSpace(lines[marker]) == "" {
		marker--
	}
	if marker < 0 || strings.TrimSpace(lines[marker]) != CriterionConflictLine {
		return lines, -1
	}
	return lines, marker
}

// strictMarker reports whether message ends with verdict as its last line,
// the last non-empty line before it is exactly CriterionConflictLine (apart
// from surrounding whitespace: no emphasis, quote or other text), at least
// one non-empty line precedes the marker, and no line before the marker is a
// marker line in any casing or markdown dress (markerLine).
func strictMarker(message, verdict string) bool {
	lines, marker := markerBeforeVerdict(message, verdict)
	if marker < 0 {
		return false
	}
	explained := false
	for _, line := range lines[:marker] {
		if markerLine(line) {
			return false
		}
		if strings.TrimSpace(line) != "" {
			explained = true
		}
	}
	return explained
}

// markerLine reports whether line is CriterionConflictLine in any casing
// once whitespace (tabs included), markdown marks ("*", "`", "_", "#", ">",
// "-", "+") and numbered list prefixes ("1." or "1)") are trimmed
// together, so "> CRITERION-CONFLICT", ">\tCRITERION-CONFLICT",
// "+ CRITERION-CONFLICT", "1. CRITERION-CONFLICT" and
// "**criterion-conflict**" are all marker lines.
func markerLine(line string) bool {
	for {
		trimmed := strings.TrimFunc(line, func(r rune) bool {
			return unicode.IsSpace(r) || strings.ContainsRune("*`_#>-+", r)
		})
		digits := strings.TrimLeftFunc(trimmed, unicode.IsDigit)
		if len(digits) < len(trimmed) && (strings.HasPrefix(digits, ".") || strings.HasPrefix(digits, ")")) {
			trimmed = digits[1:]
		}
		if trimmed == line {
			return strings.EqualFold(line, CriterionConflictLine)
		}
		line = trimmed
	}
}
