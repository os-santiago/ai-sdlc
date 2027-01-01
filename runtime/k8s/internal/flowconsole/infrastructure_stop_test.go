package flowconsole

import (
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// Issue #1092 (schema 69): an infrastructure stop (uncertain, decision
// candidate-dependencies-unavailable) names its reason in the flow instead
// of the generic uncertain stop. It stays a safe stop that raises the andon:
// an operator must complete the overlay before the work is retried. Issue
// #1303 (schema 74) names a killed run's stop the same way:
// verification-timeout or verification-out-of-memory, and issue #1852
// (schema 108) the verification-window stop.
func TestInfrastructureStopIsNamedByItsDecision(t *testing.T) {
	for _, decision := range store.VerificationInfrastructureDecisions {
		t.Run(decision, func(t *testing.T) { infrastructureStopIsNamed(t, decision) })
	}
	if len(store.VerificationInfrastructureDecisions) != 4 {
		t.Fatal("infrastructure decisions", store.VerificationInfrastructureDecisions)
	}
}

func infrastructureStopIsNamed(t *testing.T, decision string) {
	base := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
	link := store.FlowLink{WorkItem: "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b", Attempt: 1, Repository: "example/app"}
	stopped, done := base.Add(4*time.Minute), base.Add(6*time.Second)
	verdict := func(id, decision string) store.FlowVerdict {
		return store.FlowVerdict{ID: id, FlowLink: link, State: "failed", Reason: "uncertain", Cleanup: "complete", CreatedAt: base,
			ExpiresAt: base.Add(30 * time.Minute), Candidate: "execution-" + id, StoppedAt: &stopped, Decision: decision}
	}
	j := store.FlowJournal{ObservedAt: base.Add(time.Hour), Verifications: []store.FlowVerdict{verdict("missing", decision), verdict("plain", "")}}
	for _, id := range []string{"missing", "plain"} {
		j.VerificationEffects = append(j.VerificationEffects, store.FlowEffect{Parent: id, Kind: "tests", CreatedAt: base.Add(time.Second), CompletedAt: &done})
	}
	seen := map[string]flowevent.Event{}
	for _, e := range Derive(j, DeriveOptions{}) {
		if e.Stage == "verification" && e.Step == "verdict" {
			seen[e.Attributes["decision"]] = e
		}
	}
	named, plain := seen[decision], seen[""]
	if named.Kind != flowevent.KindStoppedSafely || named.Diagnostic != "uncertain" || named.Validate() != nil || plain.Kind != flowevent.KindStoppedSafely {
		t.Fatalf("verdicts %+v %+v", named, plain)
	}
	if named.ID == plain.ID {
		t.Fatal("the two stops share an id")
	}
	if c := cause(named); c != decision {
		t.Fatal("cause", c)
	}
	if c := cause(plain); c != "uncertain" {
		t.Fatal("plain cause", c)
	}
	if !andon(named) {
		t.Fatal("an infrastructure stop needs an operator: it raises the andon")
	}
	b := newFB(t, 35).admitted().stage(1, "execution", C(), "").
		stage(1, "verification", flowevent.KindStoppedSafely, "uncertain", "decision", decision)
	if f := classifyOne(t, b); f.Category != "verification-stopped" || f.Cause != decision {
		t.Fatalf("%+v", f)
	}
}
