package reviewflow

import (
	"errors"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelbroker"
)

// Issue #1856: the model stage keeps the rules that refused the reviewer's
// answer only for a model-response-policy stop, a cleanup-pending stop keeps
// them, and StopDetail prints only closed-set rules after that stage.
func TestResponsePolicyStopDetail(t *testing.T) {
	refused := modelbroker.ReviewDelivery{FailureStage: "response-policy", Refusal: "verdict-last-line", FirstRefusal: "verdict-fence"}
	stop := modelStopError("model-response-policy", refused)
	if stop != (ControllerError{Stage: "model-response-policy", Refusal: "verdict-last-line", FirstRefusal: "verdict-fence"}) {
		t.Fatalf("%+v", stop)
	}
	if other := modelStopError("model-evidence", refused); other != (ControllerError{Stage: "model-evidence"}) {
		t.Fatalf("%+v", other)
	}
	pending := cleanupPendingError("model-response-policy", stop)
	if pending != (ControllerError{Stage: "model-response-policy", CleanupPending: true, Refusal: "verdict-last-line", FirstRefusal: "verdict-fence"}) {
		t.Fatalf("%+v", pending)
	}
	for _, tc := range []struct {
		err  error
		want string
	}{
		{stop, "refusal=verdict-last-line first=verdict-fence"},
		{pending, "refusal=verdict-last-line first=verdict-fence"},
		{ControllerError{Stage: "model-response-policy", Refusal: "tool-arguments"}, "refusal=tool-arguments"},
		{ControllerError{Stage: "model-response-policy", Refusal: "tool-arguments", FirstRefusal: "x y"}, "refusal=tool-arguments"},
		{ControllerError{Stage: "model-response-policy", Refusal: "VERDICT: approve"}, ""},
		{ControllerError{Stage: "model-response-policy"}, ""},
		{ControllerError{Stage: "model-evidence", Refusal: "tool-arguments"}, ""},
		{errors.New("model-response-policy refusal=tool-arguments"), ""},
	} {
		if got := StopDetail(tc.err); got != tc.want {
			t.Fatalf("%+v: %q, want %q", tc.err, got, tc.want)
		}
	}
}
