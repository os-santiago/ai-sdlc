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

// Issue #1860: a tool-arguments rule adds the argument check that failed,
// for the stop and for the first answer of a re-asked turn, only from the
// closed set and only next to a tool-arguments rule; the model stage and a
// cleanup-pending stop keep the checks.
func TestResponsePolicyStopDetailNamesTheArgumentCheck(t *testing.T) {
	refused := modelbroker.ReviewDelivery{FailureStage: "response-policy", Refusal: "tool-arguments", FirstRefusal: "tool-arguments", ArgumentCheck: "list_dir:unknown-key", FirstArgumentCheck: "search_text:path-and-glob"}
	stop := modelStopError("model-response-policy", refused)
	pending := cleanupPendingError("model-response-policy", stop)
	if stop.ArgumentCheck != "list_dir:unknown-key" || stop.FirstArgumentCheck != "search_text:path-and-glob" || pending.ArgumentCheck != stop.ArgumentCheck || pending.FirstArgumentCheck != stop.FirstArgumentCheck {
		t.Fatalf("%+v %+v", stop, pending)
	}
	if other := modelStopError("model-evidence", refused); other != (ControllerError{Stage: "model-evidence"}) {
		t.Fatalf("%+v", other)
	}
	for _, tc := range []struct {
		err  error
		want string
	}{
		{stop, "refusal=tool-arguments argument=list_dir:unknown-key first=tool-arguments first-argument=search_text:path-and-glob"},
		{pending, "refusal=tool-arguments argument=list_dir:unknown-key first=tool-arguments first-argument=search_text:path-and-glob"},
		{ControllerError{Stage: "model-response-policy", Refusal: "reask-approval", FirstRefusal: "tool-arguments", FirstArgumentCheck: "read_file:line-range"}, "refusal=reask-approval first=tool-arguments first-argument=read_file:line-range"},
		{ControllerError{Stage: "model-response-policy", Refusal: "tool-arguments", ArgumentCheck: "read_file:../etc"}, "refusal=tool-arguments"},
		{ControllerError{Stage: "model-response-policy", Refusal: "tool-arguments", ArgumentCheck: "-"}, "refusal=tool-arguments"},
		{ControllerError{Stage: "model-response-policy", Refusal: "verdict-last-line", ArgumentCheck: "read_file:path"}, "refusal=verdict-last-line"},
		{ControllerError{Stage: "model-response-policy", Refusal: "tool-arguments", FirstRefusal: "verdict-fence", FirstArgumentCheck: "read_file:path"}, "refusal=tool-arguments first=verdict-fence"},
		{ControllerError{Stage: "model-evidence", Refusal: "tool-arguments", ArgumentCheck: "read_file:path"}, ""},
	} {
		if got := StopDetail(tc.err); got != tc.want {
			t.Fatalf("%+v: %q, want %q", tc.err, got, tc.want)
		}
	}
}

// A tool-arguments re-ask too large to send stops as model-request-too-large
// and keeps the refusal it was to repair (CodeRabbit on #1863): the model
// stage keeps the rule and check for that stage too, and StopDetail prints
// them, closed set only. Another request-too-large stop carries none.
func TestRequestTooLargeStopDetailKeepsTheArgumentRefusal(t *testing.T) {
	refused := modelbroker.ReviewDelivery{FailureStage: "request-too-large", Refusal: "tool-arguments", ArgumentCheck: "search_text:path-and-glob"}
	stop := modelStopError("model-request-too-large", refused)
	if stop != (ControllerError{Stage: "model-request-too-large", Refusal: "tool-arguments", ArgumentCheck: "search_text:path-and-glob"}) {
		t.Fatalf("%+v", stop)
	}
	for _, tc := range []struct {
		err  error
		want string
	}{
		{stop, "refusal=tool-arguments argument=search_text:path-and-glob"},
		{cleanupPendingError("model-request-too-large", stop), "refusal=tool-arguments argument=search_text:path-and-glob"},
		{modelStopError("model-request-too-large", modelbroker.ReviewDelivery{FailureStage: "request-too-large"}), ""},
		{ControllerError{Stage: "model-request-too-large", Refusal: "x y", ArgumentCheck: "search_text:path-and-glob"}, ""},
		{ControllerError{Stage: "model-reservation-request-too-large", Refusal: "tool-arguments", ArgumentCheck: "search_text:path-and-glob"}, ""},
	} {
		if got := StopDetail(tc.err); got != tc.want {
			t.Fatalf("%+v: %q, want %q", tc.err, got, tc.want)
		}
	}
}
