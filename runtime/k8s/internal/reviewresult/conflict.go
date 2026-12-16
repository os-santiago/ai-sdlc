package reviewresult

import (
	"strings"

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
//   - the last non-empty line before the verdict line is exactly
//     CriterionConflictLine, apart from surrounding spaces (no emphasis,
//     quote or other text);
//   - no other line of the message is that line, after trimming spaces and
//     markdown marks, so a quoted or repeated marker never decides.
//
// Anything else is an ordinary request for changes, which keeps the review
// repair path: a malformed marker spends a repair, never skips one.
func (r Result) CriterionConflict() bool {
	digest := authority.Digest([]byte(r.FinalMessage))
	if r.Verdict != "request_changes" || r.FinalMessage == WithheldFeedback || (r.FinalSHA256 != "" && r.FinalSHA256 != digest) || digest != r.BoundFinalSHA256() {
		return false
	}
	lines := strings.Split(strings.TrimSpace(r.FinalMessage), "\n")
	if lines[len(lines)-1] != "VERDICT: request_changes" {
		return false
	}
	marker := len(lines) - 2
	for marker >= 0 && strings.TrimSpace(lines[marker]) == "" {
		marker--
	}
	if marker < 0 || strings.TrimSpace(lines[marker]) != CriterionConflictLine {
		return false
	}
	for _, line := range lines[:marker] {
		if markerLine(line) {
			return false
		}
	}
	return true
}

// MarksCriterionConflict reports whether any line of message is the
// criterion conflict marker, after trimming spaces and markdown marks. The
// controller refuses an approval that carries one: a reviewer that judged a
// criterion unsatisfiable cannot also approve the candidate.
func MarksCriterionConflict(message string) bool {
	for _, line := range strings.Split(message, "\n") {
		if markerLine(line) {
			return true
		}
	}
	return false
}

func markerLine(line string) bool {
	return strings.EqualFold(strings.Trim(strings.TrimSpace(line), "*`_#>- "), CriterionConflictLine)
}
