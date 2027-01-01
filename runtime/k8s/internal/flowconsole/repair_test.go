package flowconsole

import (
	"fmt"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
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

// A verification repair that ended without changing the refused candidate
// (SCC exit 10) stops as repair-no-change, not as a bare worker exit (#980);
// an original generation that did stops as generation-no-change (#1327).
// Exit 10 of a review repair keeps worker-exit-10, and every other exit
// code keeps its bare worker-exit-<code>.
func TestVerificationRepairWithoutAChangeStopsAsRepairNoChange(t *testing.T) {
	base := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	ten, other := 10, 22
	link := func(item string, attempt int) store.FlowLink {
		return store.FlowLink{WorkItem: item, Attempt: attempt, Repository: "example/app"}
	}
	stopped := func(id string, l store.FlowLink, code *int) store.FlowExecution {
		return store.FlowExecution{ID: id, FlowLink: l, State: "stopped", StopReason: "uncertain", ExitCode: code, CreatedAt: base, UpdatedAt: base.Add(time.Minute)}
	}
	j := store.FlowJournal{
		ObservedAt: base.Add(time.Hour),
		Executions: []store.FlowExecution{
			stopped("execution-verification", link("8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b", 2), &ten),
			stopped("execution-verification-22", link("8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2c", 2), &other),
			stopped("execution-review", link("8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2d", 2), &ten),
			stopped("execution-original", link("8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2e", 1), &ten),
			stopped("execution-original-22", link("8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2f", 1), &other),
		},
		Repairs: []store.FlowRepair{{Child: "execution-verification", Kind: "verification"}, {Child: "execution-verification-22", Kind: "verification"},
			{Child: "execution-review", Kind: "review"}},
	}
	want := map[string]string{"8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b": "repair-no-change", "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2c": "worker-exit-22",
		"8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2d": "worker-exit-10", "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2e": "generation-no-change",
		"8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2f": "worker-exit-22"}
	seen := 0
	for _, e := range Derive(j, DeriveOptions{}) {
		if e.Stage != "execution" || e.Step != "stop" {
			continue
		}
		seen++
		if e.Kind != flowevent.KindStoppedSafely || e.Diagnostic != want[e.WorkItem] || e.Attributes["exitCode"] == "" {
			t.Fatalf("stop %+v, want %s", e, want[e.WorkItem])
		}
	}
	if seen != len(want) {
		t.Fatal("stops", seen)
	}
}

// /api/factory shows a no-change initial generation as a failed flow stopped
// at generation with the named cause, not worker-exit-10 (#1327).
func TestFactoryNamesANoChangeInitialGeneration(t *testing.T) {
	base := time.Date(2026, 12, 16, 3, 50, 0, 0, time.UTC)
	ten := candidate.NoChangeExitCode
	item := "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a30"
	j := store.FlowJournal{
		ObservedAt: base.Add(time.Hour),
		Executions: []store.FlowExecution{{ID: "execution-original", FlowLink: store.FlowLink{WorkItem: item, Attempt: 1, Repository: "example/app"},
			State: "stopped", StopReason: "uncertain", ExitCode: &ten, CreatedAt: base, UpdatedAt: base.Add(5 * time.Minute)}},
	}
	doc := Factory(Derive(j, DeriveOptions{}), Status{}, base.Add(time.Hour))
	found := false
	for _, f := range doc.Flows {
		if f.Outcome == OutcomeFailed {
			found = true
			if f.Station != "generation" || f.Category != "generation-stopped" || f.Cause != candidate.GenerationNoChangeStage {
				t.Fatalf("flow %+v", f)
			}
		}
	}
	if !found {
		t.Fatalf("no failed flow: %+v", doc.Flows)
	}
	// A later attempt with no repair row (an external review repair child)
	// keeps the raw worker exit: only an initial generation is named.
	j.Executions[0].Attempt = 2
	doc = Factory(Derive(j, DeriveOptions{}), Status{}, base.Add(time.Hour))
	found = false
	for _, f := range doc.Flows {
		if f.Outcome == OutcomeFailed {
			found = true
			if f.Cause == candidate.GenerationNoChangeStage || f.Cause != "worker-exit-10" {
				t.Fatalf("attempt 2 flow %+v", f)
			}
		}
	}
	if !found {
		t.Fatalf("no failed flow: %+v", doc.Flows)
	}
}

// A refused candidate capture (#984) stops with its named reason instead of
// uncertain: a repair whose net tree is unchanged shows repair-no-change, a
// refusal of the exported work is a failed execution with its reason, and
// every other reason is a safe stop with its reason. The reason wins over the
// step-budget exit code observed before the capture.
func TestCaptureRefusalsAreNamedOnTheLane(t *testing.T) {
	base := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	code := candidate.StepBudgetExitCode
	want := map[string]struct{ kind, diagnostic string }{
		"lifecycle":                   {flowevent.KindStoppedSafely, "capture-lifecycle"},
		"export-size":                 {flowevent.KindFailed, "capture-export-size"},
		"bundle":                      {flowevent.KindStoppedSafely, "capture-bundle"},
		"prepared-input":              {flowevent.KindStoppedSafely, "capture-prepared-input"},
		"claim-lapsed":                {flowevent.KindStoppedSafely, "capture-claim-lapsed"},
		"timeout":                     {flowevent.KindStoppedSafely, "capture-timeout"},
		"canceled":                    {flowevent.KindStoppedSafely, "capture-canceled"},
		"proof-phase":                 {flowevent.KindStoppedSafely, "capture-proof-phase"},
		"no-change":                   {flowevent.KindStoppedSafely, "capture-no-change"},
		"repair-unchanged-tree":       {flowevent.KindStoppedSafely, "repair-no-change"},
		"external-review-declaration": {flowevent.KindFailed, "capture-external-review-declaration"},
		"external-review-scope":       {flowevent.KindFailed, "capture-external-review-scope"},
		"delta-build":                 {flowevent.KindFailed, "capture-delta-build"},
		"store":                       {flowevent.KindStoppedSafely, "capture-store"},
		"internal":                    {flowevent.KindStoppedSafely, "capture-internal"},
		"format-failed":               {flowevent.KindFailed, "capture-format-failed"},
	}
	if len(want) != len(candidate.CaptureRefusals) {
		t.Fatal("every capture refusal needs a lane mapping")
	}
	for _, stepBudget := range []bool{false, true} {
		var j store.FlowJournal
		j.ObservedAt = base.Add(time.Hour)
		items := map[string]string{}
		for i, reason := range candidate.CaptureRefusals {
			item := fmt.Sprintf("8f9a2c1e-3b4d-4e5f-8a6b-%012d", i)
			items[item] = reason
			r := store.FlowExecution{ID: fmt.Sprintf("execution-%d", i), FlowLink: store.FlowLink{WorkItem: item, Attempt: 2, Repository: "example/app"},
				State: "stopped", StopReason: candidate.CaptureStopReason(reason), CreatedAt: base, UpdatedAt: base.Add(time.Minute)}
			if stepBudget {
				r.ExitCode = &code
			}
			j.Executions = append(j.Executions, r)
			j.Repairs = append(j.Repairs, store.FlowRepair{Child: r.ID, Kind: "review"})
		}
		seen := 0
		for _, e := range Derive(j, DeriveOptions{}) {
			if e.Stage != "execution" || e.Step != "stop" {
				continue
			}
			seen++
			reason := items[e.WorkItem]
			if w := want[reason]; e.Kind != w.kind || e.Diagnostic != w.diagnostic || e.Attributes["reason"] != candidate.CaptureStopReason(reason) {
				t.Fatalf("%s (step budget %v): %+v, want %+v", reason, stepBudget, e, w)
			}
			if err := e.Validate(); err != nil {
				t.Fatal(reason, err)
			}
		}
		if seen != len(want) {
			t.Fatal("stops", seen)
		}
	}
}

// A named capture stop that points at a fault stays an incident, as its
// uncertain stop did before #984; expected outcomes and verdicts on the work
// do not.
func TestCaptureStopsThatPointAtAFaultAreIncidents(t *testing.T) {
	incident := map[string]bool{"internal": true, "store": true, "prepared-input": true, "proof-phase": true, "bundle": true}
	base := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	for i, reason := range candidate.CaptureRefusals {
		j := store.FlowJournal{ObservedAt: base.Add(time.Hour), Executions: []store.FlowExecution{{ID: fmt.Sprintf("execution-%d", i),
			FlowLink: store.FlowLink{WorkItem: "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b", Attempt: 1, Repository: "example/app"},
			State:    "stopped", StopReason: candidate.CaptureStopReason(reason), CreatedAt: base, UpdatedAt: base.Add(time.Minute)}}}
		found := false
		for _, e := range Derive(j, DeriveOptions{}) {
			if e.Stage == "execution" && e.Step == "stop" {
				found = true
				if andon(e) != incident[reason] {
					t.Fatalf("%s: andon %v, want %v", reason, andon(e), incident[reason])
				}
			}
		}
		if !found {
			t.Fatal("no stop", reason)
		}
	}
	// The same diagnostic on another stage is not a capture stop.
	if andon(flowevent.Event{Stage: "review", Kind: flowevent.KindStoppedSafely, Diagnostic: "capture-store"}) {
		t.Fatal("a foreign stage's diagnostic counted")
	}
	if !andon(flowevent.Event{Stage: "execution", Kind: flowevent.KindStoppedSafely, Diagnostic: "uncertain"}) {
		t.Fatal("an uncertain stop is still an incident")
	}
}
