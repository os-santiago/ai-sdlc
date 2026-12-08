package flowconsole

import (
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// Issue #1100: a verification refused as already satisfied (the candidate
// only added tests that pass on the base code) is a safe stop that names
// its outcome, not a refusal of defective work. Every other decision stays
// a refusal.
func TestAlreadySatisfiedVerificationIsAStopNamedByItsDecision(t *testing.T) {
	base := time.Date(2026, 12, 8, 20, 14, 0, 0, time.UTC)
	link := store.FlowLink{WorkItem: "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b", Attempt: 1, Repository: "example/app"}
	stopped, done := base.Add(4*time.Minute), base.Add(6*time.Second)
	verdict := func(id, decision string) store.FlowVerdict {
		return store.FlowVerdict{ID: id, FlowLink: link, State: "failed", Reason: "comparison-failed", Cleanup: "complete", CreatedAt: base,
			ExpiresAt: base.Add(30 * time.Minute), Candidate: "execution-" + id, StoppedAt: &stopped, Decision: decision}
	}
	j := store.FlowJournal{ObservedAt: base.Add(time.Hour), Verifications: []store.FlowVerdict{verdict("satisfied", project.AlreadySatisfied), verdict("refused", "no-failing-test")}}
	for _, id := range []string{"satisfied", "refused"} {
		j.VerificationEffects = append(j.VerificationEffects, store.FlowEffect{Parent: id, Kind: "tests", CreatedAt: base.Add(time.Second), CompletedAt: &done})
	}
	kinds := map[string]string{}
	for _, e := range Derive(j, DeriveOptions{}) {
		if e.Stage == "verification" && e.Step == "verdict" {
			kinds[e.Attributes["decision"]] = e.Kind
			if e.Validate() != nil || e.Diagnostic != "comparison-failed" {
				t.Fatalf("verdict %+v", e)
			}
		}
	}
	if kinds["already-satisfied"] != flowevent.KindStoppedSafely || kinds["no-failing-test"] != flowevent.KindFailed {
		t.Fatal("verdict kinds", kinds)
	}

	b := newFB(t, 43).admitted().stage(1, "execution", C(), "").
		stage(1, "verification", flowevent.KindStoppedSafely, "comparison-failed", "decision", "already-satisfied")
	if f := classifyOne(t, b); f.Outcome != OutcomeFailed || f.Category != "verification-stopped" || f.Cause != "already-satisfied" {
		t.Fatalf("%+v", f)
	}
	// It is no andon signal: nothing needs an operator's hand.
	if andon(flowevent.Event{Stage: "verification", Step: "verdict", Kind: flowevent.KindStoppedSafely, Diagnostic: "comparison-failed"}) {
		t.Fatal("already satisfied raised the andon")
	}
	// An uncertain stop still names its diagnostic, never a decision.
	u := newFB(t, 44).admitted().stage(1, "execution", C(), "").stage(1, "verification", flowevent.KindStoppedSafely, "uncertain")
	if f := classifyOne(t, u); f.Category != "verification-stopped" || f.Cause != "uncertain" {
		t.Fatalf("%+v", f)
	}
}
