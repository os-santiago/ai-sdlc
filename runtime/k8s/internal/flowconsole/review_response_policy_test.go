package flowconsole

import (
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// Issue #1856: an independent review whose model answer the response policy
// refused is recorded with the rule that refused it (migration 0109,
// response-policy-<rule>), so the console's review verdict names that rule
// as its diagnostic and reason attribute instead of a bare uncertain. It is
// stopped safely (never a refusal of the work), the factory reads it as
// review-stopped with that cause, and the funnel class stays review-rejected
// like uncertain: it is not a provider stop.
func TestReviewResponsePolicyStopNamesItsRule(t *testing.T) {
	base := time.Date(2026, 12, 28, 20, 0, 0, 0, time.UTC)
	link := store.FlowLink{WorkItem: "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2c", Attempt: 1, Repository: "example/app"}
	done := base.Add(5 * time.Second)
	if len(store.ReviewResponsePolicyReasons) != 20 {
		t.Fatal("reasons", store.ReviewResponsePolicyReasons)
	}
	for _, reason := range store.ReviewResponsePolicyReasons {
		j := store.FlowJournal{ObservedAt: base.Add(time.Hour), Reviews: []store.FlowVerdict{{ID: "review", FlowLink: link, State: "failed", Reason: reason,
			Cleanup: "complete", CreatedAt: base, ExpiresAt: base.Add(30 * time.Minute), Candidate: "execution-review"}},
			ReviewEffects: []store.FlowEffect{{Parent: "review", Kind: "pod", CreatedAt: base.Add(time.Second), CompletedAt: &done}}}
		var verdict flowevent.Event
		for _, e := range Derive(j, DeriveOptions{}) {
			if e.Stage == "review" && e.Step == "verdict" {
				verdict = e
			}
		}
		if verdict.Kind != flowevent.KindStoppedSafely || verdict.Diagnostic != reason || verdict.Attributes["reason"] != reason || verdict.Validate() != nil || cause(verdict) != reason {
			t.Fatalf("%s: verdict %+v", reason, verdict)
		}
		b := newFB(t, 37).admitted().stage(1, "execution", C(), "").stage(1, "verification", C(), "").
			stage(1, "review", flowevent.KindStoppedSafely, reason, "reason", reason)
		f := classifyOne(t, b)
		if f.Category != "review-stopped" || f.Cause != reason || f.Station != "review" {
			t.Fatalf("%s: %+v", reason, f)
		}
		if class, phase := funnelClassOf(f.Category, f.Station, f.Cause, "", true); class != StopReviewRejected || phase != PhaseLate {
			t.Fatalf("%s: class %s %s", reason, class, phase)
		}
	}
}
