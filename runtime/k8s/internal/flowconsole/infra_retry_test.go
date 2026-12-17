package flowconsole

import (
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// Issue #1358: the infrastructure re-run record of a head is a retried
// merge step, not a verdict, so the flow stays in progress; the refusal
// after the re-run failed again is a safe stop (a platform stop, not a
// verdict on the work) that the funnel classes as required-check-infra.
func TestRequiredCheckInfraIsAPlatformStop(t *testing.T) {
	base := time.Date(2026, 12, 16, 18, 0, 0, 0, time.UTC)
	item := "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b"
	link := store.FlowLink{WorkItem: item, Attempt: 1, Repository: "example/app"}
	retry := store.FlowVerdict{ID: "merge-retry", FlowLink: link, State: "failed", Reason: store.MergeRequiredCheckInfraRetry, CreatedAt: base.Add(5 * time.Minute), ExpiresAt: base.Add(5*time.Minute + 25*time.Second)}
	journal := func(merges ...store.FlowVerdict) store.FlowJournal {
		return store.FlowJournal{ObservedAt: base.Add(time.Hour),
			WorkItems: []store.FlowWorkItem{{UUID: item, Repository: "example/app", Issues: []int{98}, Status: "running", CreatedAt: base, UpdatedAt: base}},
			Merges:    merges}
	}
	events := Derive(journal(retry), DeriveOptions{})
	var merge []flowevent.Event
	for _, e := range events {
		if e.Stage == "merge" {
			merge = append(merge, e)
		}
	}
	if len(merge) != 1 || merge[0].Step != "infra-retry" || merge[0].Kind != flowevent.KindRetried || merge[0].Diagnostic != store.MergeRequiredCheckInfraRetry {
		t.Fatal("re-run events", merge)
	}
	if f := flowWith(t, events, false); f.Outcome == OutcomeFailed {
		t.Fatal("a re-run ended the flow", f.Outcome, f.Category)
	}

	refused := store.FlowVerdict{ID: "merge-refused", FlowLink: link, State: "failed", Reason: store.MergeRequiredCheckInfra, CreatedAt: base.Add(20 * time.Minute), ExpiresAt: base.Add(20*time.Minute + 25*time.Second)}
	events = Derive(journal(retry, refused), DeriveOptions{})
	var verdict *flowevent.Event
	for i, e := range events {
		if e.Stage == "merge" && e.ID == flowevent.NewID("merge", e.Kind, e.Step, "merge-refused") {
			if e.Step != "verdict" {
				t.Fatal("refusal emitted", e.Step, e.Kind)
			}
			verdict = &events[i]
		}
	}
	if verdict == nil || verdict.Kind != flowevent.KindStoppedSafely || verdict.Diagnostic != store.MergeRequiredCheckInfra {
		t.Fatal("merge verdict", verdict)
	}
	doc := Factory(events, Status{}, base.Add(time.Hour))
	f := flowOf(t, doc, 98)
	if f.Outcome != OutcomeFailed || f.Category != "merge-stopped" || f.Cause != store.MergeRequiredCheckInfra {
		t.Fatal("outcome", f.Outcome, f.Category, f.Cause)
	}
	if f.Funnel == nil || f.Funnel.Class != StopRequiredCheckInfra || f.Funnel.Phase != PhaseLate || f.Funnel.Resolved {
		t.Fatal("funnel class", f.Funnel)
	}
}
