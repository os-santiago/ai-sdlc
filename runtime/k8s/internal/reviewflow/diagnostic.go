package reviewflow

import (
	"errors"
	"regexp"
	"slices"
	"strings"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelbroker"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/podtransport"
)

// DiagnosticStage is bounded controller metadata for the stop log, never
// model, repository or API output.
func DiagnosticStage(err error) string {
	var stopped ControllerError
	if errors.As(err, &stopped) {
		if reason := podtransport.RuntimeClassStopReason(err); stopped.Stage == "sandbox-runtime-class" && reason != "" {
			return stopped.Stage + "-" + reason
		}
		if strings.HasPrefix(stopped.Stage, "model-") {
			detail := strings.TrimPrefix(stopped.Stage, "model-")
			if step, ok := strings.CutPrefix(detail, "mailbox-read-"); ok && podtransport.KnownReadStep(step) {
				return stopped.Stage
			}
			switch {
			case reviewModelStage(detail):
				return stopped.Stage
			case workerExit.MatchString(detail):
				return stopped.Stage
			}
			return "model-" + modelbroker.SafeFailureStage(detail)
		}
		switch stopped.Stage {
		case "approval-criterion-conflict", "authority", "binding", "claim", "cleanup", "cleanup-pod", "cleanup-config", "cleanup-confirm", "commit", "config", "configuration", "expiry", "export",
			"gateway-profile-unfit", "gateway-unavailable", "import", "item-verdicts", "model", "observation", "pod",
			"preparation", "preparation-authority", "preparation-proof", "preparation-revalidate",
			"preparation-source-rate-limited", "preparation-source-credential-rejected", "preparation-source-credential-invalid",
			"preparation-source-unavailable", "preparation-source-deadline",
			"queue", "readiness", "readiness-deadline", "rejection", "rejection-commit", "request-changes", "criterion-conflict", "sandbox-runtime-class", "start", "template":
			return stopped.Stage
		}
		if detail, ok := strings.CutPrefix(stopped.Stage, "import-"); ok && podtransport.KnownImportStep(detail) {
			return stopped.Stage
		}
		for _, step := range []string{"config-refused-", "pod-refused-"} {
			if reason, ok := strings.CutPrefix(stopped.Stage, step); ok && podtransport.KnownCreateRefusal(reason) {
				return stopped.Stage
			}
		}
		for _, step := range []string{"cleanup-pod-", "cleanup-config-"} {
			if detail, ok := strings.CutPrefix(stopped.Stage, step); ok && podtransport.KnownRemovalStep(detail) {
				return stopped.Stage
			}
		}
	}
	if errors.Is(err, ErrReview) {
		return "rejected"
	}
	return "unknown"
}

// StopDetail is the bounded detail of a model-response-policy stop for the
// stop line, after its stage: "refusal=<rule>", and " first=<rule>" when a
// re-ask was sent, with each rule from modelbroker.ResponseRefusals (issue
// #1856); a tool-arguments rule adds " argument=<tool>:<check>" (or
// " first-argument=") from modelbroker.ReviewArgumentChecks (issue #1860).
// A model-request-too-large stop carries the same detail when a
// tool-arguments re-ask was too large to send. It is "" for every other
// stop and for a value outside that closed set, so it never carries model or
// repository text.
func StopDetail(err error) string {
	var stopped ControllerError
	if stage := DiagnosticStage(err); !errors.As(err, &stopped) || (stage != "model-response-policy" && stage != "model-request-too-large") || !slices.Contains(modelbroker.ResponseRefusals, stopped.Refusal) {
		return ""
	}
	detail := "refusal=" + stopped.Refusal + argumentDetail(" argument=", stopped.Refusal, stopped.ArgumentCheck)
	if slices.Contains(modelbroker.ResponseRefusals, stopped.FirstRefusal) {
		detail += " first=" + stopped.FirstRefusal + argumentDetail(" first-argument=", stopped.FirstRefusal, stopped.FirstArgumentCheck)
	}
	return detail
}

// argumentDetail is label and the argument check of a tool-arguments rule
// (issue #1860), or "" for another rule or a check outside
// modelbroker.ReviewArgumentChecks.
func argumentDetail(label, rule, check string) string {
	if rule != modelbroker.RefusalToolArguments || !slices.Contains(modelbroker.ReviewArgumentChecks, check) {
		return ""
	}
	return label + check
}

// The review controller's own model stages, beyond the shared dispatch ones.
var workerExit = regexp.MustCompile(`^worker-exit-(0|[1-9][0-9]?|1[0-9][0-9]|2[0-4][0-9]|25[0-5])$`)

func reviewModelStage(stage string) bool {
	switch stage {
	case "evidence", "mailbox-read", "request-turn-budget", "response-policy", "review-budget-exhausted", "reask-authorization", "reask-reservation", "reask-provider", "authorization-completion", "authorization-acknowledgement",
		"drive-deadline", "drive-authority", "drive-observe", "drive-exit-race", "drive-sequence":
		return true
	}
	return false
}

// removalStage refines a cleanup step with the bounded removal step that
// failed, for example cleanup-pod-observe-timeout.
func removalStage(step string, err error) string {
	if detail := podtransport.RemovalStep(err); podtransport.KnownRemovalStep(detail) {
		return step + "-" + detail
	}
	return step
}
