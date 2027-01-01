package cifailureflow

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/cifailure"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergegate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/platform/metrics"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

type fakeRounds struct {
	rounds []store.ExternalRepairRound
	err    error
	reads  int
}

func (f *fakeRounds) ExternalRepairRounds(context.Context, string) ([]store.ExternalRepairRound, error) {
	f.reads++
	return f.rounds, f.err
}

type fakeChecks struct {
	checks []cifailure.RawCheck
	err    error
	reads  int
}

func (f *fakeChecks) FailedChecks(context.Context, mergegate.Expected) ([]cifailure.RawCheck, error) {
	f.reads++
	return f.checks, f.err
}

var (
	published = strings.Repeat("c", 40)
	pushed    = strings.Repeat("d", 40)
	now       = time.UnixMilli(1_800_000_000_000)
)

func subject() Subject {
	return Subject{PublicationID: "publication-" + strings.Repeat("1", 64), CandidateID: "execution-" + strings.Repeat("2", 64),
		Expected: mergegate.Expected{Repository: "os-santiago/homedir", PullRequest: 84, HeadSHA: published, BaseSHA: strings.Repeat("a", 40), Branch: "ai-sdlc/issue-82-" + strings.Repeat("a", 32)}}
}

func planner(cfg cifailure.Config, rounds *fakeRounds, checks *fakeChecks) Planner {
	return Planner{Rounds: rounds, Checks: checks, Policy: func() (cifailure.Config, error) { return cfg, nil }, Now: func() time.Time { return now }}
}

func enabled() cifailure.Config { c := cifailure.Default(); c.Enabled = true; return c }

func buildFailure() *fakeChecks {
	return &fakeChecks{checks: []cifailure.RawCheck{{Name: "build", Conclusion: "failure", Total: 1,
		Annotations: []cifailure.RawAnnotation{{Path: ".github", StartLine: 2245, Level: "failure", Message: "Process completed with exit code 1."}}}}}
}

// round is a recorded repair round of the subject's publication: a review
// round (check=false) or a CI-failure round (check=true), discriminated by
// its items' thread IDs.
func round(t *testing.T, n int, parent, state, result string, deadline time.Time, check ...bool) store.ExternalRepairRound {
	t.Helper()
	s := subject()
	items := []externalreview.Item{{Thread: "PRRT_x" + strings.Repeat("y", n), Path: "src/A.java", Text: "finding"}}
	if len(check) > 0 && check[0] {
		items = []externalreview.Item{{Thread: "CHECK_" + strings.Repeat("a", 23) + string(rune('b'+n)), Text: `Required check "build" concluded "failure".`}}
	}
	digest, _ := externalreview.FeedbackDigest(items)
	encoded, _ := externalreview.EncodeItems(items)
	l := externalreview.Lineage{Version: externalreview.LineageVersion, PublicationID: s.PublicationID, ParentCandidateID: s.CandidateID, Round: n,
		BaseSHA: s.Expected.BaseSHA, ParentHeadSHA: parent, FeedbackSHA256: digest, StartedAt: now.Add(-time.Hour).UnixMilli(), DeadlineAt: deadline.UnixMilli()}
	raw, _ := json.Marshal(l)
	r := store.ExternalRepairRound{}
	r.ID, r.PublicationID, r.Round, r.Lineage, r.Items, r.FeedbackSHA256, r.DeadlineAt = l.ID(), s.PublicationID, n, raw, encoded, digest, deadline
	r.State, r.ResultHead = state, result
	return r
}

// Disabled, nothing is read.
func TestDisabledReadsNothing(t *testing.T) {
	rounds, checks := &fakeRounds{}, buildFailure()
	out, e := planner(cifailure.Default(), rounds, checks).Step(context.Background(), subject())
	if e != nil || out.State != "disabled" || rounds.reads+checks.reads != 0 {
		t.Fatal(out, e, rounds.reads, checks.reads)
	}
}

// A first failed required check on the published head is plan-ready, with
// the evidence counts and nothing else.
func TestPlanReady(t *testing.T) {
	out, e := planner(enabled(), &fakeRounds{}, buildFailure()).Step(context.Background(), subject())
	if e != nil || out != (Outcome{State: "plan-ready", Checks: 1, Annotations: 1}) {
		t.Fatal(out, e)
	}
}

// After a pushed external review round, the round is parented at its result:
// plan-ready at that head, lineage-refused at any other.
func TestChainHead(t *testing.T) {
	rounds := &fakeRounds{rounds: []store.ExternalRepairRound{round(t, 1, published, "pushed", pushed, now.Add(-time.Minute))}}
	s := subject()
	s.Expected.HeadSHA = pushed
	if out, e := planner(enabled(), rounds, buildFailure()).Step(context.Background(), s); e != nil || out.State != "plan-ready" {
		t.Fatal("chain head", out, e)
	}
	s.Expected.HeadSHA = strings.Repeat("9", 40)
	if out, e := planner(enabled(), rounds, buildFailure()).Step(context.Background(), s); e != nil || out.State != "lineage-refused" {
		t.Fatal("off-chain head", out, e)
	}
}

// An open round waits (no forge read); an ended round without a push, or a
// full lineage, ends the budget.
func TestOpenRoundAndBudget(t *testing.T) {
	checks := buildFailure()
	open := &fakeRounds{rounds: []store.ExternalRepairRound{round(t, 1, published, "planned", "", now.Add(time.Minute))}}
	if out, e := planner(enabled(), open, checks).Step(context.Background(), subject()); e != nil || out.State != "round-open" || checks.reads != 0 {
		t.Fatal("open round", out, e, checks.reads)
	}
	for _, state := range []string{"expired", "planned"} {
		ended := &fakeRounds{rounds: []store.ExternalRepairRound{round(t, 1, published, state, "", now.Add(-time.Minute))}}
		checks := buildFailure()
		if out, e := planner(enabled(), ended, checks).Step(context.Background(), subject()); e != nil || out.State != "budget-exhausted" || checks.reads != 0 {
			t.Fatal("ended round", state, out, e)
		}
	}
	second, third := strings.Repeat("e", 40), strings.Repeat("f", 40)
	full := &fakeRounds{rounds: []store.ExternalRepairRound{
		round(t, 1, published, "pushed", pushed, now.Add(-time.Hour)),
		round(t, 2, pushed, "pushed", second, now.Add(-time.Hour)),
		round(t, 3, second, "pushed", third, now.Add(-time.Hour)),
	}}
	s := subject()
	s.Expected.HeadSHA = third
	checks = buildFailure()
	if out, e := planner(enabled(), full, checks).Step(context.Background(), s); e != nil || out.State != "budget-exhausted" || checks.reads != 0 {
		t.Fatal("full lineage", out, e)
	}
}

// A pushed CI-failure round spends the publication's one CI round: the item
// kind discriminates it from a pushed review round, which leaves the CI
// budget open, both decided before any forge read.
func TestOneCIRoundPerPublication(t *testing.T) {
	checks := buildFailure()
	ci := &fakeRounds{rounds: []store.ExternalRepairRound{round(t, 1, published, "pushed", pushed, now.Add(-time.Minute), true)}}
	s := subject()
	s.Expected.HeadSHA = pushed
	if out, e := planner(enabled(), ci, checks).Step(context.Background(), s); e != nil || out.State != "budget-exhausted" || checks.reads != 0 {
		t.Fatal("spent CI round", out, e, checks.reads)
	}
	checks = buildFailure()
	review := &fakeRounds{rounds: []store.ExternalRepairRound{round(t, 1, published, "pushed", pushed, now.Add(-time.Minute))}}
	if out, e := planner(enabled(), review, checks).Step(context.Background(), s); e != nil || out.State != "plan-ready" || checks.reads != 1 {
		t.Fatal("review round leaves the CI budget", out, e, checks.reads)
	}
}

// A recorded round whose items cannot be decoded refuses the step rather
// than misreading the budget.
func TestUndecodableRoundItemsRefuse(t *testing.T) {
	r := round(t, 1, published, "pushed", pushed, now.Add(-time.Hour))
	r.Items = []byte(`{`)
	if _, e := planner(enabled(), &fakeRounds{rounds: []store.ExternalRepairRound{r}}, buildFailure()).Step(context.Background(), subject()); !errors.Is(e, ErrPlanner) {
		t.Fatal(e)
	}
}

// Every failure refuses rather than deciding: an invalid policy, an
// unreadable journal, unreadable or malformed evidence.
func TestRefuses(t *testing.T) {
	bad := cifailure.Config{Version: "x"}
	cases := []Planner{
		planner(bad, &fakeRounds{}, buildFailure()),
		planner(enabled(), &fakeRounds{err: errors.New("down")}, buildFailure()),
		planner(enabled(), &fakeRounds{}, &fakeChecks{err: errors.New("down")}),
		planner(enabled(), &fakeRounds{}, &fakeChecks{checks: []cifailure.RawCheck{{Name: "build", Conclusion: "cancelled"}}}),
		{Policy: func() (cifailure.Config, error) { return enabled(), nil }},
		{},
	}
	for i, p := range cases {
		if _, e := p.Step(context.Background(), subject()); !errors.Is(e, ErrPlanner) {
			t.Error("case", i, e)
		}
	}
}

// The states are the metric's closed label set.
func TestStatesAreTheMetricLabels(t *testing.T) {
	if !slices.Equal(States, metrics.CIFailureRepairStates) {
		t.Fatal(States, metrics.CIFailureRepairStates)
	}
}
