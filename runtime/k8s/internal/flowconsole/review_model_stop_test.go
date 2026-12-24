package flowconsole

import (
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// Issue #1650: an independent review stopped by its model provider is
// recorded with the model call stop it followed (migration 0093), so the
// console shows a model-provider* stop, not an uncertain verdict: the verdict
// is stopped safely (never a refusal of the work), the factory reads it as
// review-stopped with that cause, and the funnel class is
// review-provider-stopped, not review-rejected. A review stopped as
// uncertain keeps its class.
func TestReviewProviderStopIsNamedAndNeverARejection(t *testing.T) {
	base := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	link := store.FlowLink{WorkItem: "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2c", Attempt: 1, Repository: "example/app"}
	done := base.Add(5 * time.Second)
	for _, reason := range store.ReviewModelStopReasons {
		j := store.FlowJournal{ObservedAt: base.Add(time.Hour), Reviews: []store.FlowVerdict{{ID: "review", FlowLink: link, State: "failed", Reason: reason,
			Cleanup: "complete", CreatedAt: base, ExpiresAt: base.Add(30 * time.Minute), Candidate: "execution-review"}},
			ReviewEffects: []store.FlowEffect{{Parent: "review", Kind: "pod", CreatedAt: base.Add(time.Second), CompletedAt: &done}}}
		var verdict flowevent.Event
		for _, e := range Derive(j, DeriveOptions{}) {
			if e.Stage == "review" && e.Step == "verdict" {
				verdict = e
			}
		}
		if verdict.Kind != flowevent.KindStoppedSafely || verdict.Diagnostic != reason || verdict.Validate() != nil || cause(verdict) != reason {
			t.Fatalf("%s: verdict %+v", reason, verdict)
		}
	}
	for cause, want := range map[string]string{
		"model-provider-rate-limited":      StopReviewProviderStopped,
		"model-provider":                   StopReviewProviderStopped,
		"model-provider-request-too-large": StopReviewProviderStopped,
		"uncertain":                        StopReviewRejected,
		"review-budget-exhausted":          StopReviewRejected,
	} {
		b := newFB(t, 37).admitted().stage(1, "execution", C(), "").stage(1, "verification", C(), "").
			stage(1, "review", flowevent.KindStoppedSafely, cause, "reason", cause)
		f := classifyOne(t, b)
		if f.Category != "review-stopped" || f.Cause != cause || f.Station != "review" {
			t.Fatalf("%s: %+v", cause, f)
		}
		if class, phase := funnelClassOf(f.Category, f.Station, f.Cause, "", true); class != want || phase != PhaseLate {
			t.Fatalf("%s: class %s %s", cause, class, phase)
		}
	}
}
