package flowconsole

import (
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// Seen in a real evaluation journal: verification's effects (Kubernetes
// object creations) were all acknowledged about 6 s after its claim, and
// the review was created from its passed verdict about 55 s later. The
// verdict time is bounded by the next stage's creation, not the last effect.
func TestPassedVerdictEndsAtTheNextStagesCreation(t *testing.T) {
	base := time.Date(2026, 11, 26, 4, 11, 37, 0, time.UTC)
	item := "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b"
	link := store.FlowLink{WorkItem: item, Attempt: 1, Repository: "example/app"}
	done := base.Add(6 * time.Second)
	j := store.FlowJournal{
		ObservedAt: base.Add(time.Hour),
		Verifications: []store.FlowVerdict{
			{ID: "verification-1", FlowLink: link, State: "passed", Cleanup: "complete", CreatedAt: base, ExpiresAt: base.Add(30 * time.Minute), Candidate: "execution-1"},
			{ID: "verification-2", FlowLink: link, State: "failed", Reason: "comparison-failed", Cleanup: "complete", CreatedAt: base, Candidate: "execution-2"},
		},
		VerificationEffects: []store.FlowEffect{
			{Parent: "verification-1", Kind: "tests", CreatedAt: base.Add(time.Second), CompletedAt: &done},
			{Parent: "verification-2", Kind: "tests", CreatedAt: base.Add(time.Second), CompletedAt: &done},
		},
		Reviews: []store.FlowVerdict{
			{ID: "review-1", FlowLink: link, State: "queued", Cleanup: "pending", CreatedAt: base.Add(60 * time.Second), Candidate: "execution-1"},
			// A later review of another candidate must not stretch verification-2.
			{ID: "review-9", FlowLink: link, State: "queued", Cleanup: "pending", CreatedAt: base.Add(90 * time.Second), Candidate: "execution-9"},
		},
	}
	for _, e := range Derive(j, DeriveOptions{}) {
		if e.Stage != "verification" || e.Step != "verdict" {
			continue
		}
		switch e.Kind {
		case flowevent.KindCompleted:
			if !e.Time.Equal(base.Add(60*time.Second)) || e.DurationMs != 59000 {
				t.Fatal("passed verdict not bounded by the review's creation", e.Time, e.DurationMs)
			}
		case flowevent.KindFailed:
			if !e.Time.Equal(done) {
				t.Fatal("a refusal has no successor and keeps its last effect", e.Time)
			}
		}
	}
}

// A merged issue that is reopened and then refused: only the first
// rejection after the merge is the closure; the later one is a refusal.
func TestOnlyTheFirstRejectionAfterAMergeIsIssueClosed(t *testing.T) {
	base := time.Date(2026, 11, 26, 4, 0, 0, 0, time.UTC)
	item := "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b"
	merged := base.Add(6 * time.Minute)
	at := func(m int) time.Time { return base.Add(time.Duration(m) * time.Minute) }
	j := store.FlowJournal{
		ObservedAt: base.Add(time.Hour),
		WorkItems:  []store.FlowWorkItem{{UUID: item, Repository: "example/app", Issues: []int{258}, Status: "ready", CreatedAt: base, UpdatedAt: base}},
		Admissions: []store.FlowAdmission{
			{Repository: "example/app", Issue: 258, Decision: "accepted", Risk: "low", CreatedAt: base, UpdatedAt: base},
			// Listed out of order on purpose: the derivation orders by time.
			{Repository: "example/app", Issue: 258, Decision: "rejected", Risk: "high", CreatedAt: at(30), UpdatedAt: at(30)}, // reopened, refused
			{Repository: "example/app", Issue: 258, Decision: "rejected", Risk: "low", CreatedAt: at(7), UpdatedAt: at(7)},    // closed by the merge
		},
		Merges: []store.FlowVerdict{{ID: "merge-1", FlowLink: store.FlowLink{WorkItem: item, Attempt: 1, Repository: "example/app"}, State: "merged", CreatedAt: at(5), FinishedAt: &merged}},
	}
	var closedAt, refusedAt []time.Time
	for _, e := range Derive(j, DeriveOptions{}) {
		if e.Step == "after-issue-closed" {
			t.Fatal("a reopened issue's refusal labelled as the closure's")
		}
		if e.Stage == "admission" && e.Step == "issue-closed" {
			closedAt = append(closedAt, e.Time)
		}
		if e.Stage == "admission" && e.Kind == flowevent.KindFailed {
			refusedAt = append(refusedAt, e.Time)
		}
	}
	if len(closedAt) != 1 || !closedAt[0].Equal(at(7)) || len(refusedAt) != 1 || !refusedAt[0].Equal(at(30)) {
		t.Fatal("closed", closedAt, "refused", refusedAt)
	}
}

// The closed issue's next revisions, refused within the closure window at
// the same risk, are labelled after-issue-closed; a refusal after the window,
// at another risk, or after another decision stays a plain refusal.
func TestRefusalsAfterIssueClosed(t *testing.T) {
	base := time.Date(2026, 11, 26, 4, 0, 0, 0, time.UTC)
	item := "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b"
	at := func(m int) time.Time { return base.Add(time.Duration(m) * time.Minute) }
	merged := at(6)
	adm := func(m int, decision, risk string) store.FlowAdmission {
		return store.FlowAdmission{Repository: "example/app", Issue: 258, Decision: decision, Risk: risk, CreatedAt: at(m), UpdatedAt: at(m)}
	}
	j := store.FlowJournal{
		ObservedAt: base.Add(2 * time.Hour),
		WorkItems:  []store.FlowWorkItem{{UUID: item, Repository: "example/app", Issues: []int{258}, Status: "ready", CreatedAt: base, UpdatedAt: base}},
		Admissions: []store.FlowAdmission{
			adm(0, "accepted", "low"),
			adm(7, "rejected", "low"),  // issue-closed
			adm(8, "rejected", "low"),  // after-issue-closed
			adm(9, "rejected", "high"), // another risk: a refusal, and it ends the run
			adm(10, "rejected", "low"), // the run ended: a refusal
			adm(40, "rejected", "low"), // reopened later: a refusal
		},
		Merges: []store.FlowVerdict{{ID: "merge-1", FlowLink: store.FlowLink{WorkItem: item, Attempt: 1, Repository: "example/app"}, State: "merged", CreatedAt: at(5), FinishedAt: &merged}},
	}
	steps := map[time.Time]string{}
	for _, e := range Derive(j, DeriveOptions{}) {
		if e.Stage == "admission" {
			steps[e.Time] = e.Step + "/" + string(e.Kind)
		}
	}
	want := map[int]string{0: "decision/completed", 7: "issue-closed/completed", 8: "after-issue-closed/failed", 9: "decision/failed", 10: "decision/failed", 40: "decision/failed"}
	for m, w := range want {
		if steps[at(m)] != w {
			t.Errorf("minute %d: %s, want %s", m, steps[at(m)], w)
		}
	}
}

// A passed verdict's extension to the next stage's creation never passes
// the verdict row's expiry.
func TestVerdictExtensionStopsAtExpiry(t *testing.T) {
	base := time.Date(2026, 11, 26, 4, 11, 37, 0, time.UTC)
	link := store.FlowLink{WorkItem: "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b", Attempt: 1, Repository: "example/app"}
	done, expiry := base.Add(6*time.Second), base.Add(10*time.Minute)
	j := store.FlowJournal{
		ObservedAt:          base.Add(time.Hour),
		Verifications:       []store.FlowVerdict{{ID: "verification-1", FlowLink: link, State: "passed", Cleanup: "complete", CreatedAt: base, ExpiresAt: expiry, Candidate: "execution-1"}},
		VerificationEffects: []store.FlowEffect{{Parent: "verification-1", Kind: "tests", CreatedAt: base.Add(time.Second), CompletedAt: &done}},
		Reviews:             []store.FlowVerdict{{ID: "review-1", FlowLink: link, State: "queued", Cleanup: "pending", CreatedAt: base.Add(20 * time.Minute), Candidate: "execution-1"}},
	}
	for _, e := range Derive(j, DeriveOptions{}) {
		if e.Stage == "verification" && e.Kind == flowevent.KindCompleted && !e.Time.Equal(expiry) {
			t.Fatal("extension not capped at the expiry", e.Time)
		}
	}
}

// The live pattern (battery 35, #277): verification claimed at 07:49:38.726,
// every effect acknowledged within 0.35 s, a claim lease that ended seconds
// later, and the review created from the passed verdict at 07:50:31.451.
// The verification bar runs from its claim to that verdict, not to the
// effect acknowledgements.
func TestLiveVerificationSpansClaimToVerdict(t *testing.T) {
	at := func(s string) time.Time { v, _ := time.Parse(time.RFC3339Nano, "2026-11-26T"+s+"Z"); return v }
	link := store.FlowLink{WorkItem: "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b", Attempt: 1, Repository: "os-santiago/ai-sdlc-sample"}
	ack := func(s string) *time.Time { v := at(s); return &v }
	lease := at("07:49:48.726")
	j := store.FlowJournal{
		ObservedAt: at("07:55:00"),
		Verifications: []store.FlowVerdict{{ID: "verification-277", FlowLink: link, State: "passed", Cleanup: "complete",
			CreatedAt: at("07:49:34.728"), ExpiresAt: at("08:19:34.728"), ClaimUntil: &lease, Candidate: "execution-277"}},
		VerificationEffects: []store.FlowEffect{
			{Parent: "verification-277", Kind: "config", CreatedAt: at("07:49:38.726"), CompletedAt: ack("07:49:38.743")},
			{Parent: "verification-277", Kind: "baseline", CreatedAt: at("07:49:38.750"), CompletedAt: ack("07:49:38.859")},
			{Parent: "verification-277", Kind: "tests", CreatedAt: at("07:49:38.867"), CompletedAt: ack("07:49:38.959")},
			{Parent: "verification-277", Kind: "candidate", CreatedAt: at("07:49:38.968"), CompletedAt: ack("07:49:39.059")},
		},
		Reviews: []store.FlowVerdict{{ID: "review-277", FlowLink: link, State: "passed", Cleanup: "complete", CreatedAt: at("07:50:31.451"), ExpiresAt: at("08:20:31.451"), Candidate: "execution-277"}},
	}
	var verdict *flowevent.Event
	events := Derive(j, DeriveOptions{})
	for i, e := range events {
		if e.Stage == "verification" && e.Kind == flowevent.KindCompleted {
			verdict = &events[i]
		}
	}
	if verdict == nil || !verdict.Time.Equal(at("07:50:31.451")) || verdict.DurationMs != 52725 {
		t.Fatalf("verification verdict %+v", verdict)
	}
}

// Seen in a real evaluation journal: merging closes the issue, intake
// observes the closed revision, and admission rejects it. That rejection
// ends delivered work; it must not read as a refusal on every lane.
func TestAdmissionRejectionAfterMergeIsIssueClosedNotAFailure(t *testing.T) {
	base := time.Date(2026, 11, 26, 4, 0, 0, 0, time.UTC)
	item := "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b"
	merged := base.Add(6 * time.Minute)
	j := store.FlowJournal{
		ObservedAt: base.Add(time.Hour),
		WorkItems:  []store.FlowWorkItem{{UUID: item, Repository: "example/app", Issues: []int{258}, Status: "ready", CreatedAt: base, UpdatedAt: base}},
		Admissions: []store.FlowAdmission{
			{Repository: "example/app", Issue: 258, Decision: "accepted", Risk: "low", CreatedAt: base, UpdatedAt: base},
			{Repository: "example/app", Issue: 258, Decision: "rejected", Risk: "low", CreatedAt: merged.Add(30 * time.Second), UpdatedAt: merged.Add(30 * time.Second)},
			// A rejection of an issue whose work never merged stays a refusal.
			{Repository: "example/app", Issue: 259, Decision: "rejected", Risk: "low", CreatedAt: merged, UpdatedAt: merged},
		},
		Merges: []store.FlowVerdict{{ID: "merge-1", FlowLink: store.FlowLink{WorkItem: item, Attempt: 1, Repository: "example/app"}, State: "merged", CreatedAt: base.Add(5 * time.Minute), FinishedAt: &merged}},
	}
	var closed, refused int
	for _, e := range Derive(j, DeriveOptions{}) {
		if e.Stage != "admission" {
			continue
		}
		switch {
		case e.Issue == 258 && e.Step == "issue-closed" && e.Kind == flowevent.KindCompleted && e.Diagnostic == "" && e.Attributes["decision"] == "rejected":
			closed++
		case e.Issue == 258 && e.Kind == flowevent.KindFailed:
			t.Fatal("closure after merge derived as a refusal")
		case e.Issue == 259 && e.Kind == flowevent.KindFailed && e.Diagnostic == "rejected":
			refused++
		}
	}
	if closed != 1 || refused != 1 {
		t.Fatal("closed", closed, "refused", refused)
	}
}

// The live battery-35 fixture: each delivered issue ends with an
// issue-closed admission after its merge and, about 34 s later, a refusal of
// the closed issue's next revision; verification spans claim to verdict.
func TestLiveFixturePatterns(t *testing.T) {
	file, err := os.Open("../../components/flow-console/fixtures/live-battery-35.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	events, err := flowevent.Decode(file)
	if err != nil {
		t.Fatal(err)
	}
	type lane struct{ merged, closed, refused, verdict, reviewQueued, claim time.Time }
	lanes := map[int]*lane{}
	for _, e := range events {
		l := lanes[e.Issue]
		if l == nil {
			l = &lane{}
			lanes[e.Issue] = l
		}
		switch {
		case e.Stage == "merge" && e.Kind == flowevent.KindCompleted:
			l.merged = e.Time
		case e.Stage == "admission" && e.Step == "issue-closed":
			l.closed = e.Time
		case e.Stage == "admission" && e.Kind == flowevent.KindFailed:
			if e.Step != "after-issue-closed" {
				t.Fatalf("issue %d refusal after its closure not labelled: %+v", e.Issue, e)
			}
			l.refused = e.Time
		case e.Stage == "verification" && e.Kind == flowevent.KindStarted:
			l.claim = e.Time
		case e.Stage == "verification" && e.Kind == flowevent.KindCompleted:
			l.verdict = e.Time
		case e.Stage == "review" && e.Kind == flowevent.KindWaiting:
			l.reviewQueued = e.Time
		}
	}
	for _, issue := range []int{276, 277} {
		l := lanes[issue]
		if l == nil || l.merged.IsZero() || !l.closed.After(l.merged) || !l.refused.After(l.closed) || l.refused.Sub(l.closed) > time.Minute {
			t.Fatalf("issue %d post-merge pattern %+v", issue, l)
		}
		if d := l.reviewQueued.Sub(l.verdict); d < 0 || d >= time.Millisecond || l.verdict.Sub(l.claim) < 40*time.Second {
			t.Fatalf("issue %d verification does not span claim to verdict %+v", issue, l)
		}
	}
}

// A failed publication whose uncertain effect reconciliation resolved after
// the settle window shows publication / reconciled / completed or not-sent;
// a live acknowledgement within the claim and an unresolved effect do not.
func TestReconciledPublicationEffectsAreShown(t *testing.T) {
	base := time.Date(2026, 11, 26, 4, 0, 0, 0, time.UTC)
	link := store.FlowLink{WorkItem: "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b", Attempt: 1, Repository: "example/app"}
	until := base.Add(2 * time.Minute)
	live, observed := base.Add(10*time.Second), until.Add(5*time.Minute)
	verdict := func(id string) store.FlowVerdict {
		return store.FlowVerdict{ID: id, FlowLink: link, State: "failed", Reason: "uncertain", Cleanup: "complete", CreatedAt: base, ExpiresAt: base.Add(time.Hour), ClaimUntil: &until, Candidate: "execution-" + id}
	}
	j := store.FlowJournal{
		ObservedAt:   base.Add(time.Hour),
		Publications: []store.FlowVerdict{verdict("p1"), verdict("p2"), verdict("p3")},
		PublicationEffects: []store.FlowEffect{
			{Parent: "p1", Kind: "commit", CreatedAt: base.Add(time.Second), CompletedAt: &live},
			{Parent: "p1", Kind: "branch", CreatedAt: base.Add(2 * time.Second), NotSentAt: &observed},
			{Parent: "p2", Kind: "tree", CreatedAt: base.Add(time.Second), CompletedAt: &observed},
			{Parent: "p3", Kind: "tree", CreatedAt: base.Add(time.Second)},
		},
	}
	got := map[string]string{}
	for _, e := range Derive(j, DeriveOptions{}) {
		if e.Stage == "publication" && e.Step == "reconciled" {
			if e.Kind != flowevent.KindProgressed || !e.Time.Equal(observed) || e.Validate() != nil {
				t.Fatal("reconciled event", e)
			}
			got[e.Attributes["effect"]+"/"+e.Diagnostic] = e.Attributes["reason"]
		}
	}
	if len(got) != 2 || got["branch/not-sent"] != "uncertain" || got["tree/completed"] != "uncertain" {
		t.Fatal("reconciled events", got)
	}
}

// A failed merge whose uncertain effect the merge reconciler resolved after the
// settle window shows merge / reconciled; an unresolved one stays quarantined.
func TestReconciledMergeEffectsAreShown(t *testing.T) {
	base := time.Date(2026, 11, 26, 4, 0, 0, 0, time.UTC)
	link := store.FlowLink{WorkItem: "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b", Attempt: 1, Repository: "example/app"}
	until := base.Add(30 * time.Second)
	observed := until.Add(3 * time.Minute)
	verdict := func(id string) store.FlowVerdict {
		return store.FlowVerdict{ID: id, FlowLink: link, State: "failed", Reason: "uncertain", Cleanup: "complete", CreatedAt: base, ExpiresAt: until, ClaimUntil: &until, Candidate: "execution-" + id}
	}
	j := store.FlowJournal{
		ObservedAt: base.Add(time.Hour),
		Merges:     []store.FlowVerdict{verdict("m1"), verdict("m2")},
		MergeEffects: []store.FlowEffect{
			{Parent: "m1", Kind: "merge", CreatedAt: base.Add(time.Second), CompletedAt: &observed},
			{Parent: "m2", Kind: "merge", CreatedAt: base.Add(time.Second)},
		},
	}
	reconciled, quarantined := 0, 0
	for _, e := range Derive(j, DeriveOptions{}) {
		if e.Stage != "merge" {
			continue
		}
		if e.Step == "reconciled" {
			reconciled++
			if e.Kind != flowevent.KindProgressed || e.Diagnostic != "completed" || e.Attributes["effect"] != "merge" || !e.Time.Equal(observed) || e.Validate() != nil {
				t.Fatal("reconciled merge event", e)
			}
		}
		if e.Kind == flowevent.KindQuarantined {
			quarantined++
		}
	}
	if reconciled != 1 || quarantined != 1 {
		t.Fatal("merge reconciliation events", reconciled, quarantined)
	}
}

// Issue #887: a failed publication's verdict stays at its last live effect
// when reconciliation resolves an uncertain effect hours later, so the
// verdict has the same time and id before and after the reconciliation, and
// the work split counts the claim to that verdict, never the quarantine. An
// acknowledgement exactly at the end of the settle window is still live; a
// late completion and a late not-sent seal are not.
func TestLateReconciliationMovesNeitherTheVerdictNorTheWorkSplit(t *testing.T) {
	base := time.Date(2026, 11, 26, 4, 0, 0, 0, time.UTC)
	link := store.FlowLink{WorkItem: "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b", Attempt: 1, Repository: "example/app"}
	until := base.Add(2 * time.Minute)
	live, settled, late := base.Add(10*time.Second), until.Add(reconciliationSettle), base.Add(3*time.Hour)
	journal := func(resolved *time.Time) store.FlowJournal {
		return store.FlowJournal{
			ObservedAt: base.Add(4 * time.Hour),
			Publications: []store.FlowVerdict{{ID: "p1", FlowLink: link, State: "failed", Reason: "uncertain", Cleanup: "complete", CreatedAt: base,
				ExpiresAt: base.Add(time.Hour), ClaimUntil: &until, Candidate: "execution-p1"}},
			PublicationEffects: []store.FlowEffect{
				{Parent: "p1", Kind: "commit", CreatedAt: base.Add(time.Second), CompletedAt: &live},
				{Parent: "p1", Kind: "branch", CreatedAt: base.Add(2 * time.Second), CompletedAt: &settled},
				{Parent: "p1", Kind: "tree", CreatedAt: base.Add(3 * time.Second), CompletedAt: resolved},
				{Parent: "p1", Kind: "pull-request", CreatedAt: base.Add(4 * time.Second), NotSentAt: resolved},
			},
		}
	}
	verdict := func(events []flowevent.Event) flowevent.Event {
		for _, e := range events {
			if e.Stage == "publication" && e.Step == "verdict" {
				return e
			}
		}
		t.Fatal("no verdict")
		return flowevent.Event{}
	}
	before, after := Derive(journal(nil), DeriveOptions{}), Derive(journal(&late), DeriveOptions{})
	v, w := verdict(before), verdict(after)
	if v.ID != w.ID || !v.Time.Equal(settled) || !w.Time.Equal(settled) || w.DurationMs != settled.Sub(base.Add(time.Second)).Milliseconds() {
		t.Fatal("verdict moved by the reconciliation", v.Time, w.Time, w.DurationMs)
	}
	split := LaneWork(after)
	if split.ActiveMs != settled.Sub(base.Add(time.Second)).Milliseconds() || split.AutomatedMs != split.ActiveMs {
		t.Fatalf("quarantine counted as automated time %+v", split)
	}
	// Steps: three acknowledged effects (one reconciled late), the two
	// reconciliations (completed and not-sent) and the verdict; the earlier
	// read has two effects and the verdict.
	if split.AutomatedSteps != 6 || LaneWork(before).AutomatedSteps != 3 {
		t.Fatal("steps", split.AutomatedSteps, LaneWork(before).AutomatedSteps)
	}
}

// Issue #964: a merge request the release manager stopped because a required
// check failed is the merge stage's failed verdict, and the flow stops at
// merged with that reason.
func TestRequiredCheckFailedStopsAtMerged(t *testing.T) {
	base := time.Date(2026, 12, 3, 4, 0, 0, 0, time.UTC)
	item := "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b"
	link := store.FlowLink{WorkItem: item, Attempt: 1, Repository: "example/app"}
	j := store.FlowJournal{
		ObservedAt: base.Add(time.Hour),
		WorkItems:  []store.FlowWorkItem{{UUID: item, Repository: "example/app", Issues: []int{21}, Status: "running", CreatedAt: base, UpdatedAt: base}},
		Merges:     []store.FlowVerdict{{ID: "merge-1", FlowLink: link, State: "failed", Reason: "required-check-failed", CreatedAt: base.Add(5 * time.Minute), ExpiresAt: base.Add(5*time.Minute + 25*time.Second)}},
	}
	events := Derive(j, DeriveOptions{})
	var verdict *flowevent.Event
	for i, e := range events {
		if e.Stage == "merge" && e.Step == "verdict" {
			verdict = &events[i]
		}
	}
	if verdict == nil || verdict.Kind != flowevent.KindFailed || verdict.Diagnostic != "required-check-failed" || verdict.Attributes["reason"] != "required-check-failed" {
		t.Fatal("merge verdict", verdict)
	}
	f := flowWith(t, events, false)
	// The bar reads "stopped at merged: required-check-failed".
	if m := milestoneOf(t, f, MilestoneMerged); m.State != MilestoneFailed || m.Diagnostic != "required-check-failed" || f.Progress.StoppedAt != MilestoneMerged || f.Progress.Cause != "required-check-failed" {
		t.Fatal("merged milestone", m, f.Progress, bar(f))
	}
}

// Issue #1299: a merge request inserted already failed with
// required-check-failed was never queued, so the merge stage emits no
// queued event for it, only the failed verdict.
func TestRequiredCheckFailedMergeEmitsNoQueuedEvent(t *testing.T) {
	base := time.Date(2026, 12, 15, 13, 41, 19, 0, time.UTC)
	link := store.FlowLink{WorkItem: "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b", Attempt: 1, Repository: "example/app"}
	j := store.FlowJournal{
		ObservedAt: base.Add(time.Hour),
		Merges: []store.FlowVerdict{
			{ID: "merge-refused", FlowLink: link, State: "failed", Reason: "required-check-failed", CreatedAt: base, ExpiresAt: base.Add(25 * time.Second)},
			// A request that was queued and then failed keeps its queued
			// interval.
			{ID: "merge-expired", FlowLink: link, State: "failed", Reason: "expired", CreatedAt: base, ExpiresAt: base.Add(25 * time.Second)},
		},
	}
	var refused, expired []string
	for _, e := range Derive(j, DeriveOptions{}) {
		if e.Stage != "merge" {
			continue
		}
		step := e.Step + "/" + e.Kind
		if e.ID == flowevent.NewID("merge", e.Kind, e.Step, "merge-refused") {
			refused = append(refused, step)
		} else {
			expired = append(expired, step)
		}
	}
	if !slices.Equal(refused, []string{"verdict/" + flowevent.KindFailed}) {
		t.Fatal("refused merge events", refused)
	}
	if !slices.Contains(expired, "queued/"+flowevent.KindWaiting) {
		t.Fatal("expired merge events", expired)
	}
}

// Issue #1299: the release manager's refusal and the merge request's
// creation share one timestamp. Whatever the event ids (the tie-break of
// equal times), the flow stops at merged: required-check-failed instead of
// showing the merge as in progress.
func TestRequiredCheckFailedStopsAtMergedWithEqualTimestamps(t *testing.T) {
	base := time.Date(2026, 12, 15, 13, 0, 0, 0, time.UTC)
	item := "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b"
	link := store.FlowLink{WorkItem: item, Attempt: 1, Repository: "example/app"}
	at := base.Add(41*time.Minute + 19*time.Second)
	for i := range 32 {
		id := fmt.Sprintf("merge-%d", i)
		j := store.FlowJournal{
			ObservedAt: base.Add(time.Hour),
			WorkItems:  []store.FlowWorkItem{{UUID: item, Repository: "example/app", Issues: []int{82}, Status: "running", CreatedAt: base, UpdatedAt: base}},
			Merges:     []store.FlowVerdict{{ID: id, FlowLink: link, State: "failed", Reason: "required-check-failed", CreatedAt: at, ExpiresAt: at.Add(25 * time.Second)}},
		}
		events := Derive(j, DeriveOptions{})
		var verdict *flowevent.Event
		for k, e := range events {
			if e.Stage == "merge" && e.Step == "verdict" {
				verdict = &events[k]
			}
		}
		if verdict == nil || !verdict.Time.Equal(at) {
			t.Fatal(id, "verdict not at the request's creation", verdict)
		}
		f := flowWith(t, events, false)
		if f.Outcome != OutcomeFailed || f.Category != "merge-refused" || f.Cause != "required-check-failed" {
			t.Fatal(id, "outcome", f.Outcome, f.Category, f.Cause, bar(f))
		}
		if m := milestoneOf(t, f, MilestoneMerged); m.State != MilestoneFailed || m.Diagnostic != "required-check-failed" || f.Progress.StoppedAt != MilestoneMerged || f.Progress.Cause != "required-check-failed" {
			t.Fatal(id, "merged milestone", m, f.Progress, bar(f))
		}
	}
}

// Issue #978: a review that reached its step budget without a verdict is a
// safe stop with its own reason, not a refusal of the work and not a bare
// uncertain, and the flow stops at reviewed with that reason.
func TestReviewBudgetExhaustedStopsAtReviewed(t *testing.T) {
	base := time.Date(2026, 12, 4, 4, 0, 0, 0, time.UTC)
	item := "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2c"
	link := store.FlowLink{WorkItem: item, Attempt: 1, Repository: "example/app"}
	j := store.FlowJournal{
		ObservedAt: base.Add(time.Hour),
		WorkItems:  []store.FlowWorkItem{{UUID: item, Repository: "example/app", Issues: []int{23}, Status: "running", CreatedAt: base, UpdatedAt: base}},
		Reviews:    []store.FlowVerdict{{ID: "review-1", FlowLink: link, State: "failed", Reason: "review-budget-exhausted", Cleanup: "complete", CreatedAt: base.Add(5 * time.Minute), ExpiresAt: base.Add(35 * time.Minute), Candidate: "execution-1"}},
	}
	events := Derive(j, DeriveOptions{})
	var verdict *flowevent.Event
	for i, e := range events {
		if e.Stage == "review" && e.Step == "verdict" {
			verdict = &events[i]
		}
	}
	if verdict == nil || verdict.Kind != flowevent.KindStoppedSafely || verdict.Diagnostic != "review-budget-exhausted" || verdict.Attributes["reason"] != "review-budget-exhausted" {
		t.Fatal("review verdict", verdict)
	}
	f := flowWith(t, events, false)
	if m := milestoneOf(t, f, MilestoneReviewed); m.Diagnostic != "review-budget-exhausted" || f.Progress.StoppedAt != MilestoneReviewed || f.Progress.Cause != "review-budget-exhausted" {
		t.Fatal("reviewed milestone", m, f.Progress, bar(f))
	}
}

// Issue #982: a publication stopped at once because the candidate is outside
// the manifest's publication policy, or its tree plan is refused, is the
// publication stage's failed verdict with that reason (the bar reads
// "stopped at pr-published: out-of-publication-scope"); a pinned source that
// stayed unreadable within the bounded attempts is a safe stop, like an
// expiry. A
// verification that refused the candidate for the same reason before any
// pod names it as its decision.
func TestPublicationScopeRefusalsStopWithTheirReason(t *testing.T) {
	base := time.Date(2026, 12, 4, 6, 0, 0, 0, time.UTC)
	item := "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2d"
	link := store.FlowLink{WorkItem: item, Attempt: 1, Repository: "example/app"}
	for reason, kind := range map[string]string{
		"out-of-publication-scope": flowevent.KindFailed, "delta-too-large": flowevent.KindFailed,
		"tree-plan-refused": flowevent.KindFailed, "source-unavailable": flowevent.KindStoppedSafely,
		// Main moved after the candidate's source was read (issue #1265).
		"base-moved": flowevent.KindStoppedSafely,
	} {
		j := store.FlowJournal{
			ObservedAt:   base.Add(time.Hour),
			WorkItems:    []store.FlowWorkItem{{UUID: item, Repository: "example/app", Issues: []int{23}, Status: "running", CreatedAt: base, UpdatedAt: base}},
			Publications: []store.FlowVerdict{{ID: "publication-1", FlowLink: link, State: "failed", Reason: reason, Cleanup: "complete", CreatedAt: base.Add(5 * time.Minute), ExpiresAt: base.Add(35 * time.Minute), Candidate: "execution-1"}},
		}
		events := Derive(j, DeriveOptions{})
		var verdict *flowevent.Event
		for i, e := range events {
			if e.Stage == "publication" && e.Step == "verdict" {
				verdict = &events[i]
			}
		}
		if verdict == nil || verdict.Kind != kind || verdict.Diagnostic != reason || verdict.Attributes["reason"] != reason {
			t.Fatal("publication verdict", reason, verdict)
		}
		if kind != flowevent.KindFailed {
			// A safe stop reads like an expiry at publication.
			continue
		}
		f := flowWith(t, events, false)
		if m := milestoneOf(t, f, MilestonePRPublished); m.State != MilestoneFailed || m.Diagnostic != reason || f.Progress.StoppedAt != MilestonePRPublished || f.Progress.Cause != reason {
			t.Fatal("pr-published milestone", reason, m, f.Progress, bar(f))
		}
	}
	// The module-mismatch decision (issue #1353) is a failed verdict that
	// names it too.
	for _, decision := range []string{"out-of-publication-scope", "delta-too-large", "module-mismatch"} {
		stopped := base.Add(6 * time.Minute)
		j := store.FlowJournal{
			ObservedAt:    base.Add(time.Hour),
			WorkItems:     []store.FlowWorkItem{{UUID: item, Repository: "example/app", Issues: []int{23}, Status: "running", CreatedAt: base, UpdatedAt: base}},
			Verifications: []store.FlowVerdict{{ID: "verification-1", FlowLink: link, State: "failed", Reason: "comparison-failed", Decision: decision, StoppedAt: &stopped, Cleanup: "complete", CreatedAt: base.Add(5 * time.Minute), ExpiresAt: base.Add(35 * time.Minute), Candidate: "execution-1"}},
		}
		var verdict *flowevent.Event
		events := Derive(j, DeriveOptions{})
		for i, e := range events {
			if e.Stage == "verification" && e.Step == "verdict" {
				verdict = &events[i]
			}
		}
		if verdict == nil || verdict.Kind != flowevent.KindFailed || verdict.Attributes["decision"] != decision {
			t.Fatal("verification verdict", decision, verdict)
		}
	}
}
