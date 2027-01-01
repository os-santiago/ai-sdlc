package store

import (
	"encoding/json"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergegate"
)

// Issue #1502: the journal binds each refusal reason to the kind of
// terminal gate its signed command binds, so a non-required stop can never
// be recorded on a failed required check (which CI-failure repair decides
// on) and required-check-failed never on a head held only by checks that
// are not required. The infrastructure re-run record admits either kind,
// never both or neither.
func TestRefusalGateKind(t *testing.T) {
	gate := func(required, nonRequired bool) []byte {
		raw, _ := json.Marshal(mergegate.Observation{RequiredCheckFailed: required, NonRequiredCheckFailed: nonRequired, Reasons: []string{mergegate.ReasonChecksNotPassed}})
		return raw
	}
	for _, c := range []struct {
		reason                string
		required, nonRequired bool
		want                  bool
	}{
		{MergeRequiredCheckFailed, true, false, true},
		{MergeRequiredCheckFailed, false, true, false},
		{MergeRequiredCheckFailed, true, true, false},
		{MergeNonRequiredCheckInfraFailure, false, true, true},
		{MergeNonRequiredCheckInfraFailure, true, false, false},
		{MergeNonRequiredCheckFailed, false, true, true},
		{MergeNonRequiredCheckFailed, true, true, false},
		{MergeNonRequiredCheckFailed, false, false, false},
		{MergeRequiredCheckInfraRetry, true, false, true},
		{MergeRequiredCheckInfraRetry, false, true, true},
		{MergeRequiredCheckInfraRetry, true, true, false},
		{MergeRequiredCheckInfraRetry, false, false, false},
		{MergeNotSent, false, true, false},
		{"", true, false, false},
	} {
		if got := refusalGateKind(gate(c.required, c.nonRequired), c.reason); got != c.want {
			t.Errorf("%q required=%v nonRequired=%v: %v, want %v", c.reason, c.required, c.nonRequired, got, c.want)
		}
	}
	if refusalGateKind([]byte(`{"nonRequiredCheckFailed":true,"unknown":1}`), MergeNonRequiredCheckFailed) {
		t.Fatal("a gate with an unknown field was admitted")
	}
}
