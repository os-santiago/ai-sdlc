package flowconsole

import (
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// Issue #1022 (schema 76): a review stopped on a criterion conflict is a
// verdict on the issue as written. The console shows it as a failed review
// verdict named criterion-conflict, and the factory reads the flow as
// review-refused with that cause, never as an ordinary request for changes.
func TestReviewCriterionConflictIsANamedVerdict(t *testing.T) {
	base := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	link := store.FlowLink{WorkItem: "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b", Attempt: 1, Repository: "example/app"}
	done := base.Add(5 * time.Second)
	verdict := func(id, reason string) store.FlowVerdict {
		return store.FlowVerdict{ID: id, FlowLink: link, State: "failed", Reason: reason, Cleanup: "complete", CreatedAt: base,
			ExpiresAt: base.Add(30 * time.Minute), Candidate: "execution-" + id}
	}
	j := store.FlowJournal{ObservedAt: base.Add(time.Hour), Reviews: []store.FlowVerdict{verdict("conflict", store.ReviewCriterionConflict), verdict("changes", "request-changes")}}
	for _, id := range []string{"conflict", "changes"} {
		j.ReviewEffects = append(j.ReviewEffects, store.FlowEffect{Parent: id, Kind: "pod", CreatedAt: base.Add(time.Second), CompletedAt: &done})
	}
	seen := map[string]flowevent.Event{}
	for _, e := range Derive(j, DeriveOptions{}) {
		if e.Stage == "review" && e.Step == "verdict" {
			seen[e.Attributes["reason"]] = e
		}
	}
	conflict, changes := seen[store.ReviewCriterionConflict], seen["request-changes"]
	if conflict.Kind != flowevent.KindFailed || conflict.Diagnostic != "criterion-conflict" || conflict.Validate() != nil {
		t.Fatalf("conflict verdict %+v", conflict)
	}
	if changes.Kind != flowevent.KindFailed || changes.Diagnostic != "request-changes" || conflict.ID == changes.ID {
		t.Fatalf("request-changes verdict %+v", changes)
	}
	if c := cause(conflict); c != "criterion-conflict" {
		t.Fatal("cause", c)
	}
	b := newFB(t, 36).admitted().stage(1, "execution", C(), "").stage(1, "verification", C(), "").
		stage(1, "review", flowevent.KindFailed, "criterion-conflict", "reason", "criterion-conflict")
	if f := classifyOne(t, b); f.Category != "review-refused" || f.Cause != "criterion-conflict" || f.Station != "review" {
		t.Fatalf("%+v", f)
	}
}
