package publicationflow

import (
	"errors"
	"fmt"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/publication"
)

func TestDiagnosticStageIsBounded(t *testing.T) {
	for _, c := range []struct {
		err  error
		want string
	}{
		{ControllerError{Stage: "tree", Class: "status-422"}, "tree-status-422"},
		{ControllerError{Stage: "tree", Class: "transport"}, "tree-transport"},
		{ControllerError{Stage: "commit", Class: "mismatch"}, "commit-mismatch"},
		{ControllerError{Stage: "pull-request", Class: "status-5xx"}, "pull-request-status-5xx"},
		{ControllerError{Stage: "tree"}, "tree"},
		{ControllerError{Stage: "tree-plan"}, "tree-plan"},
		// A terminal refusal names its reason class (#982).
		{ControllerError{Stage: "tree-plan", Class: "out-of-publication-scope"}, "tree-plan-out-of-publication-scope"},
		{ControllerError{Stage: "tree-plan", Class: "delta-too-large"}, "tree-plan-delta-too-large"},
		{ControllerError{Stage: "tree-plan", Class: "refused"}, "tree-plan-refused"},
		{ControllerError{Stage: "tree-plan", Class: "status-422"}, "tree-plan"},
		{ControllerError{Stage: "source"}, "source"},
		{ControllerError{Stage: "source", Class: "exhausted"}, "source-exhausted"},
		{ControllerError{Stage: "source", Class: "free text"}, "source"},
		// A moved base is named before the claim and at the pull request (#1265).
		{ControllerError{Stage: "base", Class: "moved"}, "base-moved"},
		{ControllerError{Stage: "base"}, "base"},
		{ControllerError{Stage: "base", Class: "free text"}, "base"},
		{ControllerError{Stage: "pull-request", Class: publication.StopBaseMoved}, "pull-request-base-moved"},
		{ControllerError{Stage: "pull-request", Class: publication.StopMismatch}, "pull-request-mismatch"},
		// The authority stop names which check refused, from closed sets.
		{ControllerError{Stage: "authority", Class: "current-verification"}, "authority-current-verification"},
		{ControllerError{Stage: "authority", Class: "recheck-command-expired"}, "authority-recheck-command-expired"},
		{ControllerError{Stage: "authority", Class: "revision"}, "authority-revision"},
		{ControllerError{Stage: "authority", Class: "changed"}, "authority-changed"},
		{ControllerError{Stage: "authority"}, "authority"},
		{ControllerError{Stage: "authority", Class: "current-"}, "authority"},
		{ControllerError{Stage: "authority", Class: "current-free text"}, "authority"},
		{ControllerError{Stage: "authority", Class: "status-422"}, "authority"},
		{fmt.Errorf("wrapped: %w", ControllerError{Stage: "branch", Class: "fence"}), "branch-fence"},
		// Anything outside the closed sets is never echoed.
		{ControllerError{Stage: "tree", Class: "status-<html>"}, "tree"},
		{ControllerError{Stage: "tree", Class: "secret response body"}, "tree"},
		{ControllerError{Stage: "private model output"}, "unknown"},
		{errors.New("credential text"), "unknown"},
	} {
		if got := DiagnosticStage(c.err); got != c.want {
			t.Errorf("DiagnosticStage(%v) = %q, want %q", c.err, got, c.want)
		}
	}
}

// The stop's error text carries the same bounded authority detail, so a
// failing test that prints it names the check; a proof refusal names its
// step and still is a publication error.
func TestAuthorityStopNamesTheCheck(t *testing.T) {
	if got := (ControllerError{Stage: "authority", Class: "current-verification"}).Error(); got != "publication stopped at authority-current-verification" {
		t.Fatal(got)
	}
	if got := (ControllerError{Stage: "authority", Class: "secret"}).Error(); got != "publication stopped at authority" {
		t.Fatal(got)
	}
	for _, step := range ProofSteps {
		e := ProofError{Step: step}
		if proofStep(e) != step || !errors.Is(e, publication.ErrPublication) {
			t.Fatal("proof step", step)
		}
		if DiagnosticStage(ControllerError{Stage: "authority", Class: "recheck-" + step}) != "authority-recheck-"+step {
			t.Fatal("unlisted step", step)
		}
	}
	if proofStep(ProofError{Step: "elsewhere"}) != "" || proofStep(errors.New("x")) != "" {
		t.Fatal("unbounded step")
	}
}
