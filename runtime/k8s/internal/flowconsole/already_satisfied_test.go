package flowconsole

import (
	"context"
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

// A read without the stop record (a partial journal) derives the refusal as
// failed without a decision; the first complete read revises that same
// event to the already-satisfied stop (one verdict, same id), and later
// partial reads never downgrade it.
func TestCollectorRevisesARefusalIntoAnAlreadySatisfiedStop(t *testing.T) {
	base := time.Date(2026, 12, 8, 20, 14, 0, 0, time.UTC)
	link := store.FlowLink{WorkItem: "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b", Attempt: 1, Repository: "example/app"}
	done, stopped := base.Add(6*time.Second), base.Add(3*time.Minute)
	journal := func(partial, record bool) store.FlowJournal {
		v := store.FlowVerdict{ID: "satisfied", FlowLink: link, State: "failed", Reason: "comparison-failed", Cleanup: "complete", CreatedAt: base,
			ExpiresAt: base.Add(30 * time.Minute), Candidate: "execution-satisfied"}
		if record {
			v.StoppedAt, v.Decision = &stopped, project.AlreadySatisfied
		}
		return store.FlowJournal{ObservedAt: base.Add(time.Hour), Partial: partial, Verifications: []store.FlowVerdict{v},
			VerificationEffects: []store.FlowEffect{{Parent: "satisfied", Kind: "tests", CreatedAt: base.Add(time.Second), CompletedAt: &done}}}
	}
	verdicts := func(hub *Hub) []Entry {
		var out []Entry
		for _, e := range hub.Tail(0) {
			if e.Event.Stage == "verification" && e.Event.Step == "verdict" {
				out = append(out, e)
			}
		}
		return out
	}
	poll := func(hub *Hub, j store.FlowJournal) {
		collector := Collector{Hub: hub, Window: 24 * time.Hour, Limit: 10, Read: func(ctx context.Context, since time.Time, limit int) (store.FlowJournal, error) { return j, nil }}
		if _, err := collector.Poll(context.Background(), base.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	hub := NewHub(100, "journal")
	poll(hub, journal(true, false))
	first := verdicts(hub)
	if len(first) != 1 || first[0].Event.Kind != flowevent.KindFailed || first[0].Event.Attributes["decision"] != "" {
		t.Fatal("partial read", first)
	}
	poll(hub, journal(false, true))
	revised := verdicts(hub)
	if len(revised) != 1 || revised[0].Event.ID != first[0].Event.ID || revised[0].Event.Kind != flowevent.KindStoppedSafely ||
		revised[0].Event.Attributes["decision"] != "already-satisfied" || revised[0].Cursor <= first[0].Cursor {
		t.Fatal("refusal not revised into the already-satisfied stop", revised)
	}
	poll(hub, journal(true, false))
	poll(hub, journal(true, false))
	if v := verdicts(hub); len(v) != 1 || v[0].Event.Kind != flowevent.KindStoppedSafely || v[0].Event.Attributes["decision"] != "already-satisfied" {
		t.Fatal("a partial read downgraded or duplicated the stop", v)
	}
}
