package repairflow

import (
	"errors"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/platform/metrics"
)

// stageError names the step at which a repair handoff cycle stopped with a
// fixed, bounded value, so the verifier's "repair handoff stopped safely" line
// and its stop metric say why instead of "unclassified" (issue #1015: the
// verification repair handoff of a model-failure candidate failed 13 times in
// 60 s with no cause). The wrapped error is unchanged for errors.Is.
type stageError struct {
	stage string
	err   error
}

func (e stageError) Error() string { return e.stage + ": " + e.err.Error() }
func (e stageError) Unwrap() error { return e.err }

// staged wraps a non-nil err with its bounded stage; nil stays nil.
func staged(stage string, err error) error {
	if err == nil {
		return nil
	}
	return stageError{stage: stage, err: err}
}

// FailureStage is the bounded stage of a repair handoff error (Handoff or
// VerificationHandoff), or metrics.Unclassified for any other error.
func FailureStage(err error) string {
	var s stageError
	if errors.As(err, &s) {
		return s.stage
	}
	return metrics.Unclassified
}
