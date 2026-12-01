package flowconsole

import (
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// A verification repair shows on the lane as verification (failed) ->
// repair decision -> execution attempt 2 tagged as a verification repair,
// whose model calls stay generative while the rest stays automated; terminal
// decisions end the route visibly.
func TestVerificationRepairIsShownOnTheLane(t *testing.T) {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	item := "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b"
	first := store.FlowLink{WorkItem: item, Attempt: 1, Repository: "example/app"}
	call := base.Add(6 * time.Minute)
	second := store.FlowLink{WorkItem: item, Attempt: 2, Repository: "example/app"}
	j := store.FlowJournal{
		ObservedAt: base.Add(time.Hour),
		Executions: []store.FlowExecution{
			{ID: "execution-1", FlowLink: first, State: "stopped", StopReason: "candidate-captured", CreatedAt: base, UpdatedAt: base.Add(time.Minute)},
			{ID: "execution-2", FlowLink: second, State: "queued", CreatedAt: base.Add(5 * time.Minute), UpdatedAt: base.Add(5 * time.Minute)},
			{ID: "execution-3", FlowLink: store.FlowLink{WorkItem: "1f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b", Attempt: 2, Repository: "example/app"}, State: "queued", CreatedAt: base, UpdatedAt: base},
		},
		ModelCalls:      []store.FlowModelCall{{Parent: "execution-2", Sequence: 1, State: "completed", CreatedAt: &call, Finished: &call, WindowStart: call}},
		Repairs:         []store.FlowRepair{{Child: "execution-2", Kind: "verification"}, {Child: "execution-3", Kind: "review"}},
		RepairDecisions: []store.FlowRepairDecision{{FlowLink: first, VerificationID: "verification-1", Outcome: "forwarded", CreatedAt: base.Add(4 * time.Minute)}},
	}
	events := Derive(j, DeriveOptions{})
	var retried, decision *flowevent.Event
	for i, e := range events {
		if e.Kind == flowevent.KindRetried && e.Attempt == 2 && e.WorkItem == item {
			retried = &events[i]
		}
		if e.Stage == "verification" && e.Step == "repair" {
			decision = &events[i]
		}
		if e.Stage == "execution" && e.Step == "model-call" && e.Work != flowevent.WorkGenerative {
			t.Fatal("repair generation not generative", e)
		}
	}
	if retried == nil || retried.Attributes["repair"] != "verification" || retried.Attributes["previousAttempt"] != "1" || retried.Work != flowevent.WorkAutomated {
		t.Fatalf("retried %+v", retried)
	}
	if decision == nil || decision.Kind != flowevent.KindProgressed || decision.Attempt != 1 || decision.Attributes["repair"] != "verification" ||
		decision.Attributes["status"] != "forwarded" || decision.Work != flowevent.WorkAutomated {
		t.Fatalf("decision %+v", decision)
	}
	for _, e := range events {
		if e.Kind == flowevent.KindRetried && e.WorkItem != item && e.Attributes["repair"] != "review" {
			t.Fatalf("review repair child %+v", e)
		}
	}
	for outcome, kind := range map[string]string{"terminal-rejection": flowevent.KindFailed, "no-test-report": flowevent.KindStoppedSafely, "expired": flowevent.KindStoppedSafely, "not-authorized": flowevent.KindStoppedSafely} {
		j.RepairDecisions[0].Outcome = outcome
		found := false
		for _, e := range Derive(j, DeriveOptions{}) {
			if e.Stage == "verification" && e.Step == "repair" {
				found = e.Kind == kind && e.Diagnostic == outcome
			}
		}
		if !found {
			t.Fatal("terminal decision", outcome)
		}
	}
}
