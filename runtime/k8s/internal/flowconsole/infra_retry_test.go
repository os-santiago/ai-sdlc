package flowconsole

import (
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// Issue #1358: the infrastructure re-run record of a head is a retried
// merge step, not a verdict, so the flow stays in progress; the refusal
// after the re-run failed again is an ordinary required-check-failed
// verdict, so a candidate defect is never hidden as a platform stop.
func TestInfraRetryIsARetriedStep(t *testing.T) {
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

	// The re-run's own failure is refused as required-check-failed, like
	// any candidate failure: a verdict on the work, the merge-refused class.
	refused := store.FlowVerdict{ID: "merge-refused", FlowLink: link, State: "failed", Reason: store.MergeRequiredCheckFailed, CreatedAt: base.Add(20 * time.Minute), ExpiresAt: base.Add(20*time.Minute + 25*time.Second)}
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
	if verdict == nil || verdict.Kind != flowevent.KindFailed || verdict.Diagnostic != store.MergeRequiredCheckFailed {
		t.Fatal("merge verdict", verdict)
	}
	doc := Factory(events, Status{}, base.Add(time.Hour))
	f := flowOf(t, doc, 98)
	if f.Outcome != OutcomeFailed || f.Cause != store.MergeRequiredCheckFailed {
		t.Fatal("outcome", f.Outcome, f.Category, f.Cause)
	}
	if f.Funnel == nil || f.Funnel.Class != StopMergeRefused || f.Funnel.Phase != PhaseLate || f.Funnel.Resolved {
		t.Fatal("funnel class", f.Funnel)
	}
}

// Issue #1502: a stop for a check that is not required is inserted failed,
// never queued, so it has no queued interval; with a real finding
// (non-required-check-failed) it is a verdict on the work, the merge-refused
// class; on infrastructure its re-run could not clear
// (non-required-check-infra-failure) it is a safe stop (merge-stopped, not
// merge-refused).
func TestNonRequiredCheckStops(t *testing.T) {
	base := time.Date(2026, 12, 19, 2, 45, 0, 0, time.UTC)
	item := "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2c"
	link := store.FlowLink{WorkItem: item, Attempt: 1, Repository: "example/app"}
	for reason, want := range map[string]string{store.MergeNonRequiredCheckFailed: flowevent.KindFailed, store.MergeNonRequiredCheckInfraFailure: flowevent.KindStoppedSafely} {
		stop := store.FlowVerdict{ID: "merge-stop", FlowLink: link, State: "failed", Reason: reason, CreatedAt: base.Add(70 * time.Minute), ExpiresAt: base.Add(70*time.Minute + 25*time.Second)}
		journal := store.FlowJournal{ObservedAt: base.Add(2 * time.Hour),
			WorkItems: []store.FlowWorkItem{{UUID: item, Repository: "example/app", Issues: []int{110}, Status: "running", CreatedAt: base, UpdatedAt: base}},
			Merges:    []store.FlowVerdict{stop}}
		events := Derive(journal, DeriveOptions{})
		var merge []flowevent.Event
		for _, e := range events {
			if e.Stage == "merge" {
				merge = append(merge, e)
			}
		}
		if len(merge) != 1 || merge[0].Step != "verdict" || merge[0].Kind != want || merge[0].Diagnostic != reason {
			t.Fatal(reason, merge)
		}
		f := flowOf(t, Factory(events, Status{}, base.Add(2*time.Hour)), 110)
		if want == flowevent.KindFailed && (f.Outcome != OutcomeFailed || f.Funnel == nil || f.Funnel.Class != StopMergeRefused) {
			t.Fatal(reason, f.Outcome, f.Funnel)
		}
		if want == flowevent.KindStoppedSafely && (f.Category != "merge-stopped" || f.Cause != reason) {
			t.Fatal(reason, f.Outcome, f.Category, f.Cause)
		}
	}
}
