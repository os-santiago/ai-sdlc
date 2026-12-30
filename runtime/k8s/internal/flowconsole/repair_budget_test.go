package flowconsole

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/reviewresult"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// spentRepairs is the attempt order of the kinds that spent the budget.
func TestSpentRepairsIsTheChainInAttemptOrder(t *testing.T) {
	for _, c := range []struct {
		repaired string
		attempt  int
		want     string
	}{{"", 1, ""}, {"", 3, ""}, {"verification", 2, "verification"}, {"review", 2, "review"},
		{"review", 3, "verification:review"}, {"verification", 3, "review:verification"}, {"review", 4, ""}, {"other", 2, ""}} {
		if got := spentRepairs(c.repaired, c.attempt); got != c.want {
			t.Fatalf("spentRepairs(%q, %d) = %q, want %q", c.repaired, c.attempt, got, c.want)
		}
	}
}

// repairBudgetJournal is a work item whose original candidate was refused
// by verification and repaired (attempt 2), whose repair was refused by
// review and repaired again (attempt 3, per-kind budget, issue #1876), and
// whose third candidate review refused with findings: the budget is spent.
func repairBudgetJournal() (store.FlowJournal, time.Time) {
	base := time.Date(2026, 12, 30, 7, 0, 0, 0, time.UTC)
	item := "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a90"
	link := func(attempt int) store.FlowLink {
		return store.FlowLink{WorkItem: item, Attempt: attempt, Repository: "example/app"}
	}
	at := func(minutes int) time.Time { return base.Add(time.Duration(minutes) * time.Minute) }
	execution := func(id string, attempt, minutes int) store.FlowExecution {
		return store.FlowExecution{ID: id, FlowLink: link(attempt), State: "stopped", StopReason: "candidate-captured", CreatedAt: at(minutes), UpdatedAt: at(minutes + 1)}
	}
	verdict := func(id, candidate string, attempt int, state, reason string, minutes int) store.FlowVerdict {
		return store.FlowVerdict{ID: id, FlowLink: link(attempt), State: state, Reason: reason, Cleanup: "complete", CreatedAt: at(minutes),
			ExpiresAt: at(minutes + 30), Candidate: candidate}
	}
	// Each verdict ran one pod: its verdict follows its queue start, as in
	// a live journal.
	effect := func(parent string, minutes int) store.FlowEffect {
		done := at(minutes + 1)
		return store.FlowEffect{Parent: parent, Kind: "pod", CreatedAt: at(minutes).Add(time.Second), CompletedAt: &done}
	}
	third := verdict("review-3", "execution-3", 3, "failed", "request-changes", 22)
	third.Findings = []reviewresult.Finding{{Criterion: 2, Category: "missing-test", Severity: "major"}}
	return store.FlowJournal{
		ObservedAt: base.Add(time.Hour),
		Executions: []store.FlowExecution{execution("execution-1", 1, 0), execution("execution-2", 2, 6), execution("execution-3", 3, 16)},
		Repairs:    []store.FlowRepair{{Child: "execution-2", Kind: "verification"}, {Child: "execution-3", Kind: "review"}},
		Verifications: []store.FlowVerdict{verdict("verification-1", "execution-1", 1, "failed", "candidate-failed", 2),
			verdict("verification-2", "execution-2", 2, "passed", "", 8), verdict("verification-3", "execution-3", 3, "passed", "", 18)},
		VerificationEffects: []store.FlowEffect{effect("verification-1", 2), effect("verification-2", 8), effect("verification-3", 18)},
		ReviewEffects:       []store.FlowEffect{effect("review-2", 10), effect("review-3", 22)},
		RepairDecisions:     []store.FlowRepairDecision{{FlowLink: link(1), VerificationID: "verification-1", Outcome: "forwarded", CreatedAt: at(4)}},
		Reviews:             []store.FlowVerdict{verdict("review-2", "execution-2", 2, "failed", "request-changes", 10), third},
		ReviewRepairDecisions: []store.FlowReviewRepairDecision{
			{FlowLink: link(2), ReviewID: "review-2", Outcome: "forwarded", CreatedAt: at(12), RepairedKind: "verification"},
			{FlowLink: link(3), ReviewID: "review-3", Outcome: "terminal-rejection", CreatedAt: at(24), RepairedKind: "review"},
		},
	}, base
}

// eventLines renders events one per line for a failure message.
func eventLines(events []flowevent.Event) string {
	var b strings.Builder
	for _, e := range events {
		fmt.Fprintf(&b, "%s a%d %s/%s %s %s %v\n", e.Time.Format("15:04:05"), e.Attempt, e.Stage, e.Step, e.Kind, e.Diagnostic, e.Attributes)
	}
	return b.String()
}

func repairEvents(events []flowevent.Event, stage string) []flowevent.Event {
	var out []flowevent.Event
	for _, e := range events {
		if e.Stage == stage && e.Step == "repair" {
			out = append(out, e)
		}
	}
	return out
}

// The stop when the budget is spent is named: repair-budget-spent, with the
// repairs that spent it (spent verification:review), on the refused attempt's
// review stage; a forwarded review decision shows only as the child attempt.
// On /api/factory the flow is repair-refused with that cause, triggered by
// the review refusal, and keeps the refusal's findings.
func TestSpentRepairBudgetIsNamed(t *testing.T) {
	j, base := repairBudgetJournal()
	events := Derive(j, DeriveOptions{})
	review := repairEvents(events, "review")
	if len(review) != 1 {
		t.Fatalf("review repair decisions %+v", review)
	}
	e := review[0]
	if err := e.Validate(); err != nil {
		t.Fatal(err)
	}
	if e.Kind != flowevent.KindFailed || e.Diagnostic != RepairBudgetSpent || e.Attempt != 3 || e.Attributes["spent"] != "verification:review" ||
		e.Attributes["repair"] != "review" || e.Attributes["status"] != "terminal-rejection" {
		t.Fatalf("budget-spent stop %+v", e)
	}
	doc := Factory(events, Status{}, base.Add(time.Hour))
	f := failedFlow(t, doc)
	if f.Station != "repair" || f.Category != "repair-refused" || f.Cause != RepairBudgetSpent || f.Trigger == nil ||
		*f.Trigger != (FactoryCause{Station: "review", Cause: "request-changes"}) {
		t.Fatalf("flow %+v trigger %+v\nevents:\n%s", f, f.Trigger, eventLines(events))
	}
	if f.ReviewFindings == nil || len(f.ReviewFindings.Findings) != 1 || f.ReviewFindings.Findings[0] != (FactoryFinding{"missing-test", "major"}) {
		t.Fatalf("findings %+v", f.ReviewFindings)
	}
	// Findings come from the decision's own work item: a replaced work item
	// of the issue whose late verdict at the same attempt (its pod done at
	// 23m30s) falls between the verdict and the decision is not read.
	other := j
	otherLink := store.FlowLink{WorkItem: "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a91", Attempt: 3, Repository: "example/app"}
	late := store.FlowVerdict{ID: "review-other", FlowLink: otherLink, State: "failed", Reason: "request-changes", Cleanup: "complete",
		CreatedAt: base.Add(23 * time.Minute), ExpiresAt: base.Add(53 * time.Minute), Candidate: "execution-other",
		Findings: []reviewresult.Finding{{Criterion: 0, Category: "regression", Severity: "blocking"}}}
	other.Reviews = append(append([]store.FlowVerdict(nil), j.Reviews...), late)
	lateDone := base.Add(23*time.Minute + 30*time.Second)
	other.ReviewEffects = append(append([]store.FlowEffect(nil), j.ReviewEffects...),
		store.FlowEffect{Parent: late.ID, Kind: "pod", CreatedAt: base.Add(22*time.Minute + 30*time.Second), CompletedAt: &lateDone})
	other.WorkItems = []store.FlowWorkItem{
		{UUID: otherLink.WorkItem, Repository: "example/app", Issues: []int{7}, Status: "failed", CreatedAt: base.Add(-time.Hour), UpdatedAt: base.Add(-time.Hour)},
		{UUID: j.Executions[0].WorkItem, Repository: "example/app", Issues: []int{7}, Status: "running", CreatedAt: base, UpdatedAt: base},
	}
	if f := failedFlow(t, Factory(Derive(other, DeriveOptions{}), Status{}, base.Add(time.Hour))); f.ReviewFindings == nil ||
		len(f.ReviewFindings.Findings) != 1 || f.ReviewFindings.Findings[0] != (FactoryFinding{"missing-test", "major"}) {
		t.Fatalf("findings from another work item %+v", f.ReviewFindings)
	}
	// The decision names the spent chain from its own candidate's lineage,
	// even when the earlier attempts' executions and repair rows fall
	// outside the read window.
	windowed := j
	windowed.Executions, windowed.Repairs = j.Executions[2:], nil
	if review := repairEvents(Derive(windowed, DeriveOptions{}), "review"); len(review) != 1 || review[0].Attributes["spent"] != "verification:review" {
		t.Fatalf("windowed decision %+v", review)
	}
	// A verification refusal of the second repair names the same spent
	// chain.
	j.Reviews, j.ReviewRepairDecisions = j.Reviews[:1], j.ReviewRepairDecisions[:1]
	j.Verifications[2].State, j.Verifications[2].Reason = "failed", "candidate-failed"
	j.RepairDecisions = append(j.RepairDecisions, store.FlowRepairDecision{FlowLink: j.Verifications[2].FlowLink, VerificationID: "verification-3",
		Outcome: "terminal-rejection", CreatedAt: base.Add(20 * time.Minute), RepairedKind: "review"})
	verification := repairEvents(Derive(j, DeriveOptions{}), "verification")
	if len(verification) != 2 || verification[1].Diagnostic != RepairBudgetSpent || verification[1].Attributes["spent"] != "verification:review" ||
		verification[0].Kind != flowevent.KindProgressed || verification[0].Diagnostic != "" {
		t.Fatalf("verification decisions %+v", verification)
	}
}

// Under the shared budget (maxRepairs 1) the refusal of the one repair's
// candidate is named the same way with the one kind spent; a refusal of an
// original, and every other terminal outcome, keeps its own diagnostic, and
// a review decision of an original is never shown.
func TestSharedRepairBudgetSpentAndOtherOutcomes(t *testing.T) {
	j, _ := repairBudgetJournal()
	j.Executions, j.Repairs = j.Executions[:2], j.Repairs[:1]
	j.Verifications = j.Verifications[:2]
	j.Reviews = j.Reviews[:1]
	j.ReviewRepairDecisions = []store.FlowReviewRepairDecision{{FlowLink: j.Reviews[0].FlowLink, ReviewID: "review-2", Outcome: "terminal-rejection",
		CreatedAt: j.Reviews[0].CreatedAt.Add(time.Minute), RepairedKind: "verification"}}
	review := repairEvents(Derive(j, DeriveOptions{}), "review")
	if len(review) != 1 || review[0].Diagnostic != RepairBudgetSpent || review[0].Attributes["spent"] != "verification" {
		t.Fatalf("shared budget spent %+v", review)
	}
	for _, outcome := range []string{"expired", "stale", "exhausted", "not-authorized", "forwarded"} {
		j.ReviewRepairDecisions[0].Outcome = outcome
		if review := repairEvents(Derive(j, DeriveOptions{}), "review"); len(review) != 0 {
			t.Fatalf("%s shown %+v", outcome, review)
		}
	}
	// An original's refusal is not a spent budget.
	j.ReviewRepairDecisions[0].Outcome = "terminal-rejection"
	j.ReviewRepairDecisions[0].FlowLink, j.ReviewRepairDecisions[0].RepairedKind = j.Executions[0].FlowLink, ""
	if review := repairEvents(Derive(j, DeriveOptions{}), "review"); len(review) != 0 {
		t.Fatalf("original shown %+v", review)
	}
	j.RepairDecisions[0].Outcome = "terminal-rejection"
	verification := repairEvents(Derive(j, DeriveOptions{}), "verification")
	if len(verification) != 1 || verification[0].Diagnostic != "terminal-rejection" || verification[0].Attributes["spent"] != "" {
		t.Fatalf("original verification refusal %+v", verification)
	}
}

// A repair decision published from a partial read (no execution_repairs
// grant yet) lacks the spent budget; the first complete read revises it in
// place under the same id (Collector.Poll's stopVerdict), and a later
// partial read never downgrades it.
func TestCompleteReadRevisesTheSpentRepairBudget(t *testing.T) {
	if !stopVerdict(flowevent.Event{Stage: "verification", Step: "repair", Kind: flowevent.KindFailed}) ||
		!stopVerdict(flowevent.Event{Stage: "review", Step: "repair", Kind: flowevent.KindFailed}) ||
		stopVerdict(flowevent.Event{Stage: "verification", Step: "repair", Kind: flowevent.KindProgressed}) {
		t.Fatal("stopVerdict selection")
	}
	read := func(repaired string, partial bool) store.FlowJournal {
		j, _ := repairBudgetJournal()
		j.Executions, j.Repairs = j.Executions[:2], j.Repairs[:1]
		j.Verifications = j.Verifications[:2]
		j.Verifications[1].State, j.Verifications[1].Reason = "failed", "candidate-failed"
		j.Reviews, j.ReviewEffects, j.ReviewRepairDecisions = nil, nil, nil
		j.RepairDecisions = append(j.RepairDecisions, store.FlowRepairDecision{FlowLink: j.Verifications[1].FlowLink, VerificationID: "verification-2",
			Outcome: "terminal-rejection", CreatedAt: j.Verifications[1].CreatedAt.Add(2 * time.Minute), RepairedKind: repaired})
		if partial {
			j.Repairs = nil
		}
		j.Partial = partial
		return j
	}
	reads := []store.FlowJournal{read("", true), read("verification", false), read("", true)}
	hub := NewHub(100, "journal")
	c := Collector{Hub: hub, Window: 24 * time.Hour, Limit: 100, Read: func(context.Context, time.Time, int) (store.FlowJournal, error) {
		j := reads[0]
		reads = reads[1:]
		return j, nil
	}}
	decision := func() flowevent.Event {
		var got flowevent.Event
		for _, e := range hub.Events() {
			if e.Stage == "verification" && e.Step == "repair" && e.Attempt == 2 {
				got = e
			}
		}
		return got
	}
	at := read("", false).ObservedAt
	if _, err := c.Poll(context.Background(), at); err != nil {
		t.Fatal(err)
	}
	if got := decision(); got.Diagnostic != "terminal-rejection" || got.Attributes["spent"] != "" {
		t.Fatalf("partial %+v", got)
	}
	for range 2 {
		if _, err := c.Poll(context.Background(), at); err != nil {
			t.Fatal(err)
		}
		if got := decision(); got.Diagnostic != RepairBudgetSpent || got.Attributes["spent"] != "verification" {
			t.Fatalf("revised %+v", got)
		}
	}
}
