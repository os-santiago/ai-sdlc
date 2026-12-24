package flowconsole

import (
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// A stranded publication (issue #1508) is one blocked merge event on its
// lane with the closed reason; its supersession adds one stopped-safely
// event; re-deriving the same rows yields the same event ids.
func TestStrandedPublicationEvents(t *testing.T) {
	now := time.Date(2026, 12, 19, 15, 0, 0, 0, time.UTC)
	first, finished := now.Add(-40*time.Minute), now.Add(-5*time.Minute)
	j := store.FlowJournal{ObservedAt: now, Strandings: []store.FlowStranding{
		{PublicationID: "publication-a", WorkItem: "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b", Attempt: 1, Repository: "os-santiago/demo", Issue: 5, Reason: store.StrandedReviewConfiguration, State: "stranded", FirstObservedAt: first, ObservedAt: now},
		{PublicationID: "publication-b", WorkItem: "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2c", Attempt: 2, Repository: "os-santiago/demo", Issue: 6, Reason: store.StrandedRecipe, State: store.SupersessionSuperseded, FirstObservedAt: first, ObservedAt: finished, FinishedAt: &finished},
		{PublicationID: "publication-c", WorkItem: "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2d", Attempt: 1, Repository: "os-santiago/demo", Issue: 7, Reason: store.StrandedAuthority, State: store.SupersessionUncertain, FirstObservedAt: first, ObservedAt: finished, FinishedAt: &finished},
		{PublicationID: "publication-d", WorkItem: "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2e", Attempt: 1, Repository: "os-santiago/demo", Issue: 8, Reason: store.StrandedIntake, State: store.SupersessionMerged, FirstObservedAt: first, ObservedAt: finished, FinishedAt: &finished},
	}}
	events := Derive(j, DeriveOptions{})
	type key struct {
		issue      int
		kind, diag string
	}
	got := map[key]flowevent.Event{}
	for _, e := range events {
		if e.Stage != "merge" {
			continue
		}
		if e.Validate() != nil {
			t.Fatal("invalid event", e)
		}
		got[key{e.Issue, e.Kind, e.Diagnostic}] = e
	}
	want := []key{
		{5, flowevent.KindBlocked, DiagnosticMergeStranded},
		{6, flowevent.KindBlocked, DiagnosticMergeStranded}, {6, flowevent.KindStoppedSafely, DiagnosticMergeSuperseded},
		{7, flowevent.KindBlocked, DiagnosticMergeStranded}, {7, flowevent.KindStoppedSafely, DiagnosticMergeSupersessionUncertain},
		{8, flowevent.KindBlocked, DiagnosticMergeStranded}, {8, flowevent.KindCompleted, DiagnosticMergeMergedOutside},
	}
	if len(got) != len(want) {
		t.Fatal("stranding events", got)
	}
	for _, k := range want {
		e, ok := got[k]
		if !ok {
			t.Fatal("missing", k, got)
		}
		if e.Attributes["reason"] == "" || e.Component != "release-manager" || e.WorkItem == "" {
			t.Fatal("event without its reason or lane", e)
		}
	}
	if got[key{5, flowevent.KindBlocked, DiagnosticMergeStranded}].Attributes["reason"] != "review-configuration" || !got[key{5, flowevent.KindBlocked, DiagnosticMergeStranded}].Time.Equal(first) {
		t.Fatal("stranded event reason or time", got[key{5, flowevent.KindBlocked, DiagnosticMergeStranded}])
	}
	again := Derive(j, DeriveOptions{})
	if len(again) != len(events) {
		t.Fatal("re-derivation changed the events")
	}
	for i := range events {
		if events[i].ID != again[i].ID {
			t.Fatal("unstable event id", events[i], again[i])
		}
	}
}

// A changed stranding reason revises the published blocked event in place:
// same ID, the new reason, even after the capacity bound evicted it.
func TestStrandedEventIsRefreshedWhenItsReasonChanges(t *testing.T) {
	now := time.Date(2026, 12, 19, 15, 0, 0, 0, time.UTC)
	row := func(reason string) []flowevent.Event {
		return Derive(store.FlowJournal{ObservedAt: now, Strandings: []store.FlowStranding{
			{PublicationID: "publication-a", WorkItem: "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b", Attempt: 1, Repository: "os-santiago/demo", Issue: 5, Reason: reason, State: "stranded", FirstObservedAt: now.Add(-time.Hour), ObservedAt: now},
		}}, DeriveOptions{})
	}
	refreshable := func(e flowevent.Event) bool { return intakeHold(e) || strandingEvent(e) }
	hub := NewHub(8, "journal")
	first := row(store.StrandedReviewConfiguration)
	if len(first) != 1 || hub.Refresh(first, refreshable) != 0 || hub.Publish(first) != 1 {
		t.Fatal("a new stranding is published, not refreshed", first)
	}
	changed := row(store.StrandedAuthority)
	if changed[0].ID != first[0].ID {
		t.Fatal("a changed reason changed the event id")
	}
	if hub.Refresh(changed, refreshable) != 1 {
		t.Fatal("a changed reason was not refreshed")
	}
	var found []flowevent.Event
	for _, e := range hub.Events() {
		if strandingEvent(e) {
			found = append(found, e)
		}
	}
	if len(found) != 1 || found[0].Attributes["reason"] != "authority" {
		t.Fatal("the console kept the old reason", found)
	}
	if hub.Refresh(changed, refreshable) != 0 {
		t.Fatal("an unchanged stranding was refreshed")
	}
}

// A retried publication (issue #1587) is not shown blocked: its lane already
// stopped and a newer generation replaced it. Only its supersession outcome
// is an event, with the retried reason.
func TestRetriedPublicationShowsOnlyItsSupersession(t *testing.T) {
	now := time.Date(2026, 12, 21, 15, 0, 0, 0, time.UTC)
	first, finished := now.Add(-2*time.Minute), now.Add(-time.Minute)
	events := Derive(store.FlowJournal{ObservedAt: now, Strandings: []store.FlowStranding{
		{PublicationID: "publication-a", WorkItem: "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b", Attempt: 1, Repository: "os-santiago/demo", Issue: 15, Reason: store.StrandedRetried, State: "stranded", FirstObservedAt: first, ObservedAt: first},
		{PublicationID: "publication-b", WorkItem: "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2c", Attempt: 1, Repository: "os-santiago/demo", Issue: 16, Reason: store.StrandedRetried, State: store.SupersessionSuperseded, FirstObservedAt: first, ObservedAt: first, FinishedAt: &finished},
	}}, DeriveOptions{})
	var merge []flowevent.Event
	for _, e := range events {
		if e.Stage == "merge" {
			merge = append(merge, e)
		}
	}
	if len(merge) != 1 || merge[0].Issue != 16 || merge[0].Kind != flowevent.KindStoppedSafely || merge[0].Diagnostic != DiagnosticMergeSuperseded ||
		merge[0].Attributes["reason"] != store.StrandedRetried || merge[0].Validate() != nil {
		t.Fatal("retried publication events", merge)
	}
}
