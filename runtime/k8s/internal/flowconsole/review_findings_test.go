package flowconsole

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/reviewresult"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// reviewFindingsJournal is a lane whose candidate passed verification and
// whose review then requested changes with findings (issue #1504, the
// otel-example-quarkus#5 shape: the review refused the repair child).
func reviewFindingsJournal(findings []reviewresult.Finding) (store.FlowJournal, time.Time) {
	base := time.Date(2026, 12, 19, 7, 0, 0, 0, time.UTC)
	link := store.FlowLink{WorkItem: "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a77", Attempt: 2, Repository: "example/app"}
	done := base.Add(4 * time.Minute)
	verdict := func(id, state, reason string, at time.Time) store.FlowVerdict {
		return store.FlowVerdict{ID: id, FlowLink: link, State: state, Reason: reason, Cleanup: "complete", CreatedAt: at,
			ExpiresAt: at.Add(30 * time.Minute), Candidate: "execution-child"}
	}
	review := verdict("review-child", "failed", "request-changes", base.Add(3*time.Minute))
	review.Findings = findings
	return store.FlowJournal{
		ObservedAt:    base.Add(time.Hour),
		Executions:    []store.FlowExecution{{ID: "execution-child", FlowLink: link, State: "stopped", StopReason: "candidate-captured", CreatedAt: base, UpdatedAt: base.Add(time.Minute)}},
		Verifications: []store.FlowVerdict{verdict("verification-child", "passed", "", base.Add(time.Minute))},
		Reviews:       []store.FlowVerdict{review},
		ReviewEffects: []store.FlowEffect{{Parent: "review-child", Kind: "pod", CreatedAt: base.Add(3*time.Minute + time.Second), CompletedAt: &done}},
	}, base
}

func reviewVerdict(t *testing.T, events []flowevent.Event) flowevent.Event {
	t.Helper()
	for _, e := range events {
		if e.Stage == "review" && e.Step == "verdict" {
			if err := e.Validate(); err != nil {
				t.Fatal(err)
			}
			return e
		}
	}
	t.Fatal("no review verdict")
	return flowevent.Event{}
}

// The console's flow detail for an issue refused at review lists the failed
// criterion indexes and the finding categories and severities from the
// recorded decision, and nothing else from it: the verdict event's
// attributes, the /api/factory flow and the snapshot JSON carry only the
// enumerated values (issue #1504).
func TestReviewVerdictShowsEnumeratedFindingsOnly(t *testing.T) {
	findings := []reviewresult.Finding{
		{Criterion: 3, Category: "missing-test", Severity: "major"},
		{Criterion: 1, Category: "criterion-unmet", Severity: "blocking"},
		{Criterion: 0, Category: "regression", Severity: "blocking"},
		{Criterion: 3, Category: "missing-test", Severity: "major"},
	}
	j, base := reviewFindingsJournal(findings)
	events := Derive(j, DeriveOptions{})
	v := reviewVerdict(t, events)
	if v.Kind != flowevent.KindFailed || v.Diagnostic != "request-changes" || v.Attributes["criteria"] != "1:3" ||
		v.Attributes["findings"] != "criterion-unmet.blocking:regression.blocking:missing-test.major" {
		t.Fatalf("verdict %+v", v)
	}
	doc := Factory(events, Status{}, base.Add(time.Hour))
	f := failedFlow(t, doc)
	if f.Category != "review-refused" || f.Cause != "request-changes" || f.ReviewFindings == nil {
		t.Fatalf("flow %+v", f)
	}
	want := FactoryReviewFindings{Criteria: []int{1, 3}, Findings: []FactoryFinding{{"criterion-unmet", "blocking"}, {"regression", "blocking"}, {"missing-test", "major"}}}
	got := *f.ReviewFindings
	if len(got.Criteria) != 2 || got.Criteria[0] != 1 || got.Criteria[1] != 3 || len(got.Findings) != 3 || got.More {
		t.Fatalf("findings %+v", got)
	}
	for i := range want.Findings {
		if got.Findings[i] != want.Findings[i] {
			t.Fatalf("findings %+v", got)
		}
	}
	raw, err := json.Marshal(f)
	if err != nil || !strings.Contains(string(raw), `"reviewFindings":{"criteria":[1,3],"findings":[{"category":"criterion-unmet","severity":"blocking"},{"category":"regression","severity":"blocking"},{"category":"missing-test","severity":"major"}]}`) {
		t.Fatal("factory JSON", string(raw), err)
	}
	// The journal holds no reviewer text, and no event or flow invents
	// any: nothing beyond the enumerated attribute values is rendered.
	all, _ := json.Marshal(struct {
		Events []flowevent.Event
		Doc    FactoryDocument
	}{events, doc})
	for _, text := range []string{"FINDING", "VERDICT", "request_changes", "severity=", "criterion="} {
		if strings.Contains(string(all), text) {
			t.Fatal("free text", text)
		}
	}
}

// A review without findings (recorded before migration 0086, a reviewer
// that wrote no finding line, or a console without the review_findings
// grant) reads exactly as before: no criteria or findings attribute and no
// reviewFindings on the flow.
func TestReviewVerdictWithoutFindingsIsUnchanged(t *testing.T) {
	j, base := reviewFindingsJournal(nil)
	events := Derive(j, DeriveOptions{})
	v := reviewVerdict(t, events)
	if _, ok := v.Attributes["criteria"]; ok {
		t.Fatalf("criteria %+v", v)
	}
	if _, ok := v.Attributes["findings"]; ok {
		t.Fatalf("findings %+v", v)
	}
	if f := failedFlow(t, Factory(events, Status{}, base.Add(time.Hour))); f.ReviewFindings != nil {
		t.Fatalf("flow %+v", f)
	}
}

// The findings attribute stays within the event contract's value bound:
// pairs beyond it end in "more", which the factory reports as More.
func TestReviewFindingAttributesStayBounded(t *testing.T) {
	var all []reviewresult.Finding
	for _, s := range reviewresult.FindingSeverities {
		for _, c := range reviewresult.FindingCategories {
			all = append(all, reviewresult.Finding{Criterion: 2, Category: c, Severity: s})
		}
	}
	criteria, findings := reviewFindingAttributes(all)
	if criteria != "2" || !flowevent.IsValue(findings) || len(findings) > 64 || !strings.HasSuffix(findings, ":more") || !strings.HasPrefix(findings, "criterion-unmet.blocking:") {
		t.Fatalf("%q %q", criteria, findings)
	}
	r := parseReviewFindings(criteria, findings)
	if r == nil || !r.More || len(r.Findings) == 0 {
		t.Fatalf("%+v", r)
	}
	// Invalid recorded values are skipped; a malformed attribute is ignored.
	if c, f := reviewFindingAttributes([]reviewresult.Finding{{Criterion: 1, Category: "style", Severity: "major"}}); c != "" || f != "" {
		t.Fatal(c, f)
	}
	for _, bad := range [][2]string{{"0", ""}, {"01", ""}, {"a", ""}, {"", "style.major"}, {"", "defect"}, {"", "more"}, {"", "defect.major:more:defect.minor"}, {"1:", ""}} {
		if parseReviewFindings(bad[0], bad[1]) != nil {
			t.Fatal("parsed", bad)
		}
	}
}

// A partial read (the console without the review_findings grant) published
// the verdict without findings; the first complete read revises it in place
// under the same id (Collector.Poll's stopVerdict).
func TestCompleteReadRevisesTheReviewVerdictWithFindings(t *testing.T) {
	if !stopVerdict(flowevent.Event{Stage: "review", Step: "verdict", Kind: flowevent.KindFailed}) ||
		stopVerdict(flowevent.Event{Stage: "review", Step: "verdict", Kind: flowevent.KindCompleted}) ||
		stopVerdict(flowevent.Event{Stage: "review", Step: "claim", Kind: flowevent.KindFailed}) {
		t.Fatal("stopVerdict selection")
	}
	partial, _ := reviewFindingsJournal(nil)
	partial.Partial = true
	complete, _ := reviewFindingsJournal([]reviewresult.Finding{{Criterion: 2, Category: "defect", Severity: "major"}})
	reads := []store.FlowJournal{partial, complete}
	hub := NewHub(100, "journal")
	c := Collector{Hub: hub, Window: 24 * time.Hour, Limit: 100, Read: func(context.Context, time.Time, int) (store.FlowJournal, error) {
		j := reads[0]
		reads = reads[1:]
		return j, nil
	}}
	for range 2 {
		if _, err := c.Poll(context.Background(), complete.ObservedAt); err != nil {
			t.Fatal(err)
		}
	}
	var got flowevent.Event
	for _, e := range hub.Events() {
		if e.Stage == "review" && e.Step == "verdict" {
			got = e
		}
	}
	if got.Attributes["criteria"] != "2" || got.Attributes["findings"] != "defect.major" {
		t.Fatalf("revised %+v", got)
	}
}
