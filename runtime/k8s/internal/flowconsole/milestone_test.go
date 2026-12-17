package flowconsole

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
)

// bar renders a flow's milestones compactly: one letter per milestone
// (r reached, i reached by inference, c current, b blocked, f failed,
// s stopped, p pending, n not-configured).
func bar(f FactoryFlow) string {
	letter := map[string]string{MilestoneReached: "r", MilestoneCurrent: "c", MilestoneBlocked: "b", MilestoneFailed: "f",
		MilestoneStopped: "s", MilestonePending: "p", MilestoneNotConfigured: "n"}
	var b strings.Builder
	for _, m := range f.Milestones {
		l := letter[m.State]
		if m.Inferred {
			l = "i"
		}
		if l == "" {
			l = "?"
		}
		b.WriteString(l)
	}
	return b.String()
}

func milestoneOf(t *testing.T, f FactoryFlow, name string) FactoryMilestone {
	t.Helper()
	for _, m := range f.Milestones {
		if m.Name == name {
			return m
		}
	}
	t.Fatal("no milestone", name)
	return FactoryMilestone{}
}

func flowWith(t *testing.T, events []flowevent.Event, outer bool) FactoryFlow {
	t.Helper()
	doc := FactoryFor(events, Status{}, events[len(events)-1].Time.Add(time.Minute), DeriveOptions{OuterLoop: outer})
	if len(doc.Flows) != 1 || doc.OuterLoop != outer {
		t.Fatal("flows", len(doc.Flows))
	}
	return doc.Flows[0]
}

// outerEvent is a flow-event v3 outer-loop event (stage build, release,
// deploy or production-verify, owned by delivery-controller). The v2
// contract does not validate it yet, so it is built without Validate.
func outerEvent(b *fb, dt time.Duration, stage, kind, diagnostic string) {
	deliveryEvent(b, dt, "rest-heroes", "0123456789ab", stage, OuterStepVerdict, kind, diagnostic)
}

// rawDelivery appends one v3 outer event as given.
func rawDelivery(b *fb, dt time.Duration, module, revision, stage, step, kind, diagnostic string) {
	b.at = b.at.Add(dt)
	b.events = append(b.events, flowevent.Event{Version: "ai-sdlc.flow-event/v3", ID: flowevent.NewID("outer-test", strconv.Itoa(b.issue), strconv.Itoa(len(b.events))),
		Time: b.at, Component: "delivery-controller", Repository: "example-org/service", Issue: b.issue, WorkItem: b.item, Attempt: 1,
		Stage: stage, Step: step, Kind: kind, Work: flowevent.WorkAutomated, Diagnostic: diagnostic,
		Attributes: map[string]string{AttributeModule: module, AttributeRevision: revision}})
}

// deliveryEvent is a v3 outer event of one module and revision with its
// step. A revision's first event is preceded by its run-start event naming
// that module (tests of other plans emit planRun first).
func deliveryEvent(b *fb, dt time.Duration, module, revision, stage, step, kind, diagnostic string) {
	planned := step == OuterStepPlan
	for _, e := range b.events {
		planned = planned || (e.Step == OuterStepPlan && e.Attributes[AttributeRevision] == revision)
	}
	if !planned && revisionPattern.MatchString(revision) && flowevent.IsName(module) {
		rawDelivery(b, dt, "", revision, StageBuild, OuterStepPlan, flowevent.KindStarted, "")
		b.events[len(b.events)-1].Attributes = map[string]string{AttributeRevision: revision, AttributeModules: module, AttributeModuleCount: "1"}
		dt = 0
	}
	rawDelivery(b, dt, module, revision, stage, step, kind, diagnostic)
}

// deliver runs one module of a revision through the outer stages up to and
// including last, each with a pipeline step and its verdict.
func deliver(b *fb, module, revision string, last int) {
	for n, stage := range []string{StageBuild, StageRelease, StageDeploy, StageProductionVerify} {
		if InnerMilestones+n > last {
			return
		}
		deliveryEvent(b, time.Second, module, revision, stage, "pipeline", flowevent.KindStarted, "")
		deliveryEvent(b, time.Second, module, revision, stage, OuterStepVerdict, flowevent.KindCompleted, "")
	}
}

func TestMilestonesAreTheContractedOrder(t *testing.T) {
	want := []string{"issue-received", "admitted", "generating", "verified", "reviewed", "pr-published", "merged", "built", "released", "deployed", "production-verified"}
	if strings.Join(Milestones, ",") != strings.Join(want, ",") || InnerMilestones != 7 {
		t.Fatal(Milestones)
	}
	// The outer milestones map from the delivery stages, in order.
	for i, stage := range []string{StageBuild, StageRelease, StageDeploy, StageProductionVerify} {
		if stageMilestone[stage] != InnerMilestones+i {
			t.Error("outer stage", stage, stageMilestone[stage])
		}
	}
	// v3: exactly the outer stages map to the outer milestones, and the
	// delivery controller owns them.
	for _, stage := range flowevent.Stages {
		if (stageMilestone[stage] >= InnerMilestones) != slices.Contains(flowevent.OuterStages, stage) {
			t.Error("stage mapped to the wrong loop", stage)
		}
	}
	for _, stage := range flowevent.OuterStages {
		if flowevent.ComponentOf(stage) != ComponentDeliveryController {
			t.Fatal("outer stage owner", stage)
		}
	}
	if flowevent.Version != "ai-sdlc.flow-event/v3" {
		t.Fatal("the contract version changed")
	}
}

// A normal delivery reaches every inner milestone with its own event's time;
// the outer milestones are not configured, or, with the outer loop, built is
// current.
func TestProgressNormalDelivery(t *testing.T) {
	b := newFB(t, 101).admitted().stage(1, "execution", C(), "").delivered(1)
	f := flowWith(t, b.events, false)
	if bar(f) != "rrrrrrrnnnn" || f.Progress != (FactoryProgress{Reached: 7, Total: 7}) {
		t.Fatalf("%s %+v", bar(f), f.Progress)
	}
	var last time.Time
	for _, m := range f.Milestones[:InnerMilestones] {
		if m.At == nil || m.At.Before(last) {
			t.Fatalf("milestone %s without its time or out of order", m.Name)
		}
		last = *m.At
	}
	if at := milestoneOf(t, f, MilestoneMerged).At; !at.Equal(f.Decided.Time) {
		t.Fatal("merged is not the delivery", at)
	}
	if at := milestoneOf(t, f, MilestoneIssueReceived).At; !at.Equal(b.events[0].Time) {
		t.Fatal("issue-received is not the intake event", at)
	}
	if m := milestoneOf(t, f, MilestoneGenerating); m.Attempt != 1 || !m.At.Equal(b.events[4].Time) {
		t.Fatalf("generating is not the execution claim %+v", m)
	}
	o := flowWith(t, b.events, true)
	if bar(o) != "rrrrrrrcppp" || o.Progress != (FactoryProgress{Reached: 7, Total: 11, Current: MilestoneBuilt}) {
		t.Fatalf("%s %+v", bar(o), o.Progress)
	}
}

// Milestones in progress: each verdict reaches its milestone, the next one
// is current.
func TestProgressInProgress(t *testing.T) {
	b := newFB(t, 102).add(0, 0, "intake", "observed", C(), "")
	steps := []struct {
		build func()
		bar   string
	}{
		{func() {}, "rcppppp"},
		{func() { b.add(time.Second, 0, "admission", "decision", C(), "", "decision", "accepted") }, "rrcpppp"},
		{func() {
			b.add(time.Second, 1, "planning", "work-item", C(), "").add(time.Second, 1, "execution", "queued", flowevent.KindWaiting, "")
		}, "rrcpppp"},
		{func() { b.add(time.Second, 1, "execution", "claim", flowevent.KindStarted, "") }, "rrrcppp"},
		{func() { b.add(time.Minute, 1, "execution", "candidate", C(), "") }, "rrrcppp"},
		{func() { b.stage(1, "verification", C(), "") }, "rrrrcpp"},
		{func() { b.stage(1, "review", C(), "") }, "rrrrrcp"},
		{func() { b.stage(1, "publication", C(), "") }, "rrrrrrc"},
	}
	for i, s := range steps {
		s.build()
		f := flowWith(t, b.events, false)
		if got := bar(f)[:InnerMilestones]; got != s.bar || f.Progress.StoppedAt != "" {
			t.Fatalf("step %d: %s %+v", i, got, f.Progress)
		}
		if f.Progress.Reached != strings.Count(s.bar, "r") || f.Progress.Current != Milestones[strings.Index(s.bar, "c")] {
			t.Fatalf("step %d: %+v", i, f.Progress)
		}
	}
}

// A verification refusal stops the bar at verified with the refusal's cause;
// the later milestones stay pending.
func TestProgressVerificationRefusal(t *testing.T) {
	b := newFB(t, 103).admitted().stage(1, "execution", C(), "").stage(1, "verification", flowevent.KindFailed, "comparison-failed", "decision", "candidate-failed")
	f := flowWith(t, b.events, false)
	if bar(f) != "rrrfpppnnnn" || f.Progress != (FactoryProgress{Reached: 3, Total: 7, StoppedAt: MilestoneVerified, Cause: "candidate-failed"}) {
		t.Fatalf("%s %+v", bar(f), f.Progress)
	}
	if m := milestoneOf(t, f, MilestoneVerified); m.Diagnostic != "candidate-failed" || !m.At.Equal(f.Decided.Time) || m.Attempt != 1 {
		t.Fatalf("%+v", m)
	}
	// A stop without a verdict is stopped, not failed; a generation stop
	// stops at generating even though its claim had reached it.
	s := newFB(t, 104).admitted().stage(1, "execution", flowevent.KindStoppedSafely, "authority-revoked")
	g := flowWith(t, s.events, false)
	if bar(g) != "rrspppp"+"nnnn" || g.Progress.StoppedAt != MilestoneGenerating || g.Progress.Cause != "authority-revoked" || g.Progress.Reached != 2 {
		t.Fatalf("%s %+v", bar(g), g.Progress)
	}
	// An admission refusal stops at admitted.
	a := newFB(t, 105).add(0, 0, "intake", "observed", C(), "").add(time.Second, 0, "admission", "decision", flowevent.KindFailed, "rejected", "decision", "rejected")
	if h := flowWith(t, a.events, true); bar(h) != "rfppppppppp" || h.Progress.StoppedAt != MilestoneAdmitted || h.Progress.Total != 11 {
		t.Fatalf("%s %+v", bar(h), h.Progress)
	}
}

// A repair follows the newest attempt: the milestones from verified on
// return to pending with a repair badge, and the repaired attempt's verdicts
// reach them again.
func TestProgressRepairFollowsTheNewestAttempt(t *testing.T) {
	b := newFB(t, 106).admitted().stage(1, "execution", C(), "").stage(1, "verification", C(), "").
		stage(1, "review", flowevent.KindFailed, "request-changes", "reason", "request-changes")
	if f := flowWith(t, b.events, false); f.Progress.StoppedAt != MilestoneReviewed || bar(f)[:7] != "rrrrfpp" {
		t.Fatalf("%s %+v", bar(f), f.Progress)
	}
	b.add(time.Minute, 1, "review", "repair", flowevent.KindProgressed, "", "repair", "review", "status", "forwarded").
		add(time.Second, 2, "execution", "attempt", flowevent.KindRetried, "", "previousAttempt", "1", "repair", "review").
		add(time.Second, 2, "execution", "queued", flowevent.KindWaiting, "")
	f := flowWith(t, b.events, false)
	if bar(f)[:7] != "rrrcppp" || f.Progress != (FactoryProgress{Reached: 3, Total: 7, Current: MilestoneVerified, Attempt: 2, Repair: "review"}) {
		t.Fatalf("%s %+v", bar(f), f.Progress)
	}
	// Generating keeps the first attempt's claim until the repair's own.
	if m := milestoneOf(t, f, MilestoneGenerating); m.Attempt != 1 {
		t.Fatalf("%+v", m)
	}
	b.add(time.Second, 2, "execution", "claim", flowevent.KindStarted, "").add(time.Minute, 2, "execution", "candidate", C(), "").
		stage(2, "verification", C(), "")
	f = flowWith(t, b.events, false)
	if bar(f)[:7] != "rrrrcpp" || milestoneOf(t, f, MilestoneGenerating).Attempt != 2 || milestoneOf(t, f, MilestoneVerified).Attempt != 2 {
		t.Fatalf("%s %+v", bar(f), f.Milestones)
	}
	b.stage(2, "review", C(), "").stage(2, "publication", C(), "").stage(2, "merge", C(), "")
	f = flowWith(t, b.events, false)
	if bar(f)[:7] != "rrrrrrr" || f.Progress.Reached != 7 || f.Progress.Attempt != 2 || f.Progress.Repair != "review" {
		t.Fatalf("%s %+v", bar(f), f.Progress)
	}
	// A repaired attempt refused again stops at verified for that attempt.
	r := newFB(t, 107).admitted().stage(1, "execution", C(), "").stage(1, "verification", flowevent.KindFailed, "comparison-failed", "decision", "candidate-failed").
		add(time.Minute, 1, "verification", "repair", flowevent.KindProgressed, "", "repair", "verification", "status", "forwarded").
		add(time.Second, 2, "execution", "attempt", flowevent.KindRetried, "", "previousAttempt", "1", "repair", "verification").
		stage(2, "execution", C(), "").stage(2, "verification", flowevent.KindFailed, "comparison-failed", "decision", "test-deleted").
		add(time.Minute, 2, "verification", "repair", flowevent.KindFailed, "terminal-rejection", "repair", "verification", "status", "terminal-rejection")
	g := flowWith(t, r.events, false)
	if bar(g)[:7] != "rrrfppp" || g.Progress != (FactoryProgress{Reached: 3, Total: 7, StoppedAt: MilestoneVerified, Cause: "terminal-rejection", Attempt: 2, Repair: "verification"}) {
		t.Fatalf("%s %+v", bar(g), g.Progress)
	}
}

// An external review round is a sub-state of merged; its child attempt
// returns the bar to verified; a passed deadline blocks merged.
func TestProgressExternalReviewWait(t *testing.T) {
	b := newFB(t, 108).admitted().stage(1, "execution", C(), "").stage(1, "verification", C(), "").stage(1, "review", C(), "").stage(1, "publication", C(), "").
		add(time.Minute, 1, "external-review", "round", flowevent.KindStarted, "", "round", "1")
	f := flowWith(t, b.events, false)
	m := milestoneOf(t, f, MilestoneMerged)
	if bar(f)[:7] != "rrrrrrc" || m.State != MilestoneCurrent || m.Sub != "external-review" || f.Progress.Current != MilestoneMerged {
		t.Fatalf("%s %+v", bar(f), m)
	}
	blocked := newFB(t, 108)
	blocked.events = append(blocked.events, b.events...)
	blocked.at = b.at
	blocked.add(time.Hour, 1, "external-review", "round", flowevent.KindBlocked, "deadline-passed", "round", "1")
	g := flowWith(t, blocked.events, false)
	if m := milestoneOf(t, g, MilestoneMerged); bar(g)[:7] != "rrrrrrb" || m.Diagnostic != "deadline-passed" || m.Sub != "external-review" || g.Progress.StoppedAt != "" {
		t.Fatalf("%s %+v", bar(g), m)
	}
	b.add(time.Minute, 1, "external-review", "child", flowevent.KindProgressed, "", "round", "1", "childAttempt", "2").
		add(time.Second, 2, "execution", "queued", flowevent.KindWaiting, "").
		add(time.Second, 2, "execution", "attempt", flowevent.KindRetried, "", "previousAttempt", "1")
	f = flowWith(t, b.events, false)
	if bar(f)[:7] != "rrrcppp" || f.Progress.Attempt != 2 || f.Progress.Repair != "external-review" || milestoneOf(t, f, MilestoneMerged).Sub != "" {
		t.Fatalf("%s %+v", bar(f), f.Progress)
	}
	b.add(time.Second, 2, "execution", "claim", flowevent.KindStarted, "").add(time.Minute, 2, "execution", "candidate", C(), "").
		stage(2, "verification", C(), "").stage(2, "review", C(), "").stage(2, "publication", C(), "").
		add(time.Minute, 1, "external-review", "round", C(), "", "round", "1", "status", "pushed").
		stage(1, "merge", C(), "")
	if f := flowWith(t, b.events, false); bar(f)[:7] != "rrrrrrr" || f.Outcome != OutcomeDelivered {
		t.Fatalf("%s %+v", bar(f), f.Progress)
	}
}

// A lapsed lease blocks the milestone it holds back, with its diagnostic,
// and never reads as failed.
func TestProgressBlockedLease(t *testing.T) {
	b := newFB(t, 110).admitted().add(time.Second, 1, "execution", "queued", flowevent.KindWaiting, "").
		add(time.Second, 1, "execution", "claim", flowevent.KindStarted, "").
		add(time.Minute, 1, "execution", "lease", flowevent.KindBlocked, "lease-lapsed")
	f := flowWith(t, b.events, false)
	m := milestoneOf(t, f, MilestoneGenerating)
	if f.Outcome != OutcomeInProgress || bar(f)[:7] != "rrbpppp" || m.Diagnostic != "lease-lapsed" || f.Progress != (FactoryProgress{Reached: 2, Total: 7, Current: MilestoneGenerating}) {
		t.Fatalf("%s %+v %+v", bar(f), m, f.Progress)
	}
	// A person needed at admission blocks admitted.
	a := newFB(t, 111).add(0, 0, "intake", "observed", C(), "").
		add(time.Second, 0, "admission", "decision", flowevent.KindBlocked, "needs-human", "decision", "needs-human")
	if g := flowWith(t, a.events, false); bar(g)[:7] != "rbppppp" || milestoneOf(t, g, MilestoneAdmitted).Diagnostic != "needs-human" {
		t.Fatalf("%s %+v", bar(g), g.Milestones)
	}
	// A decision awaiting the author stops admitted (issue #1356).
	c := newFB(t, 113).add(0, 0, "intake", "observed", C(), "").
		add(time.Second, 0, "admission", "decision", flowevent.KindBlocked, "needs-clarification", "decision", "needs-clarification")
	if g := flowWith(t, c.events, false); bar(g)[:7] != "rsppppp" || g.Progress.StoppedAt != MilestoneAdmitted || g.Progress.Cause != "needs-clarification" {
		t.Fatalf("%s %+v", bar(g), g.Progress)
	}
}

// A flow in progress never shows a failed or stopped milestone, even when
// one of its work items stopped (a newer one carries it on).
func TestProgressInProgressNeverFails(t *testing.T) {
	b := newFB(t, 112).admitted()
	b.add(time.Second, 1, "execution", "queued", flowevent.KindWaiting, "")
	first := b.item
	b.item = "00000000-0000-4000-8000-000000000112"
	b.add(time.Second, 0, "admission", "decision", flowevent.KindFailed, "rejected", "decision", "rejected").
		add(time.Second, 0, "admission", "decision", C(), "", "decision", "accepted").
		add(time.Second, 1, "planning", "work-item", C(), "").
		add(time.Second, 1, "execution", "queued", flowevent.KindWaiting, "")
	b.item = first
	b.add(time.Minute, 1, "execution", "stop", flowevent.KindStoppedSafely, "authority-revoked")
	f := flowWith(t, b.events, true)
	if f.Outcome != OutcomeInProgress || strings.ContainsAny(bar(f), "fs") || f.Progress.StoppedAt != "" || f.Progress.Current != MilestoneGenerating {
		t.Fatalf("%s %+v", bar(f), f.Progress)
	}
}

// Synthetic flow-event v3 outer-loop events reach built, released, deployed
// and production-verified with no other change; a failed outer stage stops
// the bar there; without the outer loop they stay not-configured.
func TestProgressOuterLoop(t *testing.T) {
	b := newFB(t, 113).admitted().stage(1, "execution", C(), "").delivered(1)
	outerEvent(b, time.Minute, StageBuild, flowevent.KindStarted, "")
	f := flowWith(t, b.events, true)
	if bar(f) != "rrrrrrrcppp" || f.Progress.Current != MilestoneBuilt {
		t.Fatalf("%s %+v", bar(f), f.Progress)
	}
	outerEvent(b, time.Minute, StageBuild, flowevent.KindCompleted, "")
	outerEvent(b, time.Minute, StageRelease, flowevent.KindCompleted, "")
	outerEvent(b, time.Minute, StageDeploy, flowevent.KindCompleted, "")
	if f := flowWith(t, b.events, true); bar(f) != "rrrrrrrrrrc" || f.Progress.Current != MilestoneProductionVerified || f.Progress.Reached != 10 {
		t.Fatalf("%s %+v", bar(f), f.Progress)
	}
	failed := append([]flowevent.Event(nil), b.events...)
	outerEvent(b, time.Minute, StageProductionVerify, flowevent.KindCompleted, "")
	f = flowWith(t, b.events, true)
	if bar(f) != "rrrrrrrrrrr" || f.Progress != (FactoryProgress{Reached: 11, Total: 11, Revision: "0123456789ab"}) || f.Outcome != OutcomeDelivered {
		t.Fatalf("%s %+v", bar(f), f.Progress)
	}
	completed := map[string]time.Time{}
	for _, e := range b.events {
		if e.Kind == flowevent.KindCompleted {
			completed[e.Stage] = e.Time
		}
	}
	for i, stage := range []string{StageBuild, StageRelease, StageDeploy, StageProductionVerify} {
		if m := f.Milestones[InnerMilestones+i]; m.At == nil || !m.At.Equal(completed[stage]) {
			t.Fatalf("%s at %v", m.Name, m.At)
		}
	}
	// Without the outer loop the same events change nothing.
	if g := flowWith(t, b.events, false); bar(g) != "rrrrrrrnnnn" || g.Progress != (FactoryProgress{Reached: 7, Total: 7}) {
		t.Fatalf("%s %+v", bar(g), g.Progress)
	}
	// A failed smoke check stops at production-verified with its cause; a
	// delivery stays a delivery (merged keeps meaning delivered).
	s := newFB(t, 113)
	s.events, s.at = failed, b.at
	outerEvent(s, time.Minute, StageProductionVerify, flowevent.KindFailed, "smoke-failed")
	g := flowWith(t, s.events, true)
	if bar(g) != "rrrrrrrrrrf" || g.Progress != (FactoryProgress{Reached: 10, Total: 11, StoppedAt: MilestoneProductionVerified, Cause: "smoke-failed", Revision: "0123456789ab", Module: "rest-heroes"}) || g.Outcome != OutcomeDelivered {
		t.Fatalf("%s %+v", bar(g), g.Progress)
	}
	// A deploy stopped without a verdict, then retried and running: in
	// progress again, never failed.
	d := newFB(t, 113)
	d.events, d.at = append([]flowevent.Event(nil), failed[:len(failed)-1]...), b.at
	outerEvent(d, time.Minute, StageDeploy, flowevent.KindStoppedSafely, "rollout-timeout")
	if h := flowWith(t, d.events, true); bar(h) != "rrrrrrrrrsp" || h.Progress.StoppedAt != MilestoneDeployed {
		t.Fatalf("%s %+v", bar(h), h.Progress)
	}
	outerEvent(d, time.Minute, StageDeploy, flowevent.KindRetried, "")
	if h := flowWith(t, d.events, true); bar(h) != "rrrrrrrrrcp" || h.Progress.Current != MilestoneDeployed {
		t.Fatalf("%s %+v", bar(h), h.Progress)
	}
	// An outer event before the merge does not count: outer stages follow a
	// delivery.
	e := newFB(t, 116).admitted().stage(1, "execution", C(), "")
	outerEvent(e, time.Minute, StageBuild, flowevent.KindCompleted, "")
	if h := flowWith(t, e.events, true); bar(h) != "rrrcppppppp" {
		t.Fatalf("%s %+v", bar(h), h.Progress)
	}
}

// The live snapshot of 2026-12-01: #14 merged; #2's external review child
// was refused at verification and its repair ended in a terminal rejection;
// #1 was refused at verification without a recorded decide reason.
func TestProgressLiveFixture(t *testing.T) {
	doc := FactoryFor(loadFactoryFixture(t), Status{}, liveFactoryNow, DeriveOptions{})
	cases := map[int]struct {
		bar      string
		progress FactoryProgress
	}{
		14: {"rrrrrrrnnnn", FactoryProgress{Reached: 7, Total: 7}},
		2:  {"rrrfpppnnnn", FactoryProgress{Reached: 3, Total: 7, StoppedAt: MilestoneVerified, Cause: "terminal-rejection", Attempt: 2, Repair: "external-review"}},
		1:  {"rrrfpppnnnn", FactoryProgress{Reached: 3, Total: 7, StoppedAt: MilestoneVerified, Cause: CauseNotRecorded}},
	}
	for issue, want := range cases {
		f := flowOf(t, doc, issue)
		if bar(f) != want.bar || f.Progress != want.progress {
			t.Errorf("#%d: %s %+v", issue, bar(f), f.Progress)
		}
	}
	// #2 follows its newest work item (the first stopped uncertain) and its
	// child attempt: generating is the child's claim.
	f := flowOf(t, doc, 2)
	if m := milestoneOf(t, f, MilestoneGenerating); m.Attempt != 2 || m.At.Format("15:04:05") != "08:34:39" {
		t.Fatalf("%+v", m)
	}
	if m := milestoneOf(t, f, MilestoneAdmitted); m.At.Format("15:04:05") != "08:16:09" {
		t.Fatalf("admitted is not the head's admission %+v", m)
	}
	if m := milestoneOf(t, flowOf(t, doc, 14), MilestoneMerged); m.At.Format("15:04:05") != "08:45:23" {
		t.Fatalf("%+v", m)
	}
}

// A reopened issue starts a new cycle: issue-received is its reopen, not the
// first delivery's intake.
func TestProgressReopenedIssueStartsANewCycle(t *testing.T) {
	b := newFB(t, 117).admitted().stage(1, "execution", C(), "").delivered(1).
		add(time.Minute, 0, "intake", "observed", C(), "", "generation", "2").
		add(time.Second, 0, "admission", "issue-closed", C(), "", "decision", "rejected")
	if f := flowWith(t, b.events, false); bar(f)[:7] != "rrrrrrr" {
		t.Fatalf("labels reopened the flow: %s", bar(f))
	}
	b.add(time.Hour, 0, "intake", "observed", C(), "", "generation", "3")
	reopened := b.at
	b.add(time.Second, 0, "admission", "decision", C(), "", "decision", "accepted")
	b.item = "00000000-0000-4000-8000-000000000117"
	b.add(time.Second, 1, "planning", "work-item", C(), "").add(time.Second, 1, "execution", "queued", flowevent.KindWaiting, "")
	f := flowWith(t, b.events, false)
	if bar(f)[:7] != "rrcpppp" || !milestoneOf(t, f, MilestoneIssueReceived).At.Equal(reopened) || f.Progress.Current != MilestoneGenerating {
		t.Fatalf("%s %+v", bar(f), f.Milestones[0])
	}
}

// A milestone whose own event fell out of the window is reached by
// inference when a later one was reached; its time stays unknown.
func TestProgressInfersMilestonesOutsideTheWindow(t *testing.T) {
	b := newFB(t, 118).admitted().stage(1, "execution", C(), "").stage(1, "verification", C(), "")
	f := flowWith(t, b.events[1:], false) // the intake event is not retained
	m := milestoneOf(t, f, MilestoneIssueReceived)
	if bar(f)[:7] != "irrrcpp" || m.At != nil || !m.Inferred || f.Progress.Reached != 4 {
		t.Fatalf("%s %+v", bar(f), m)
	}
}

// /api/factory?lane= serves one flow; the document reports the outer loop
// and the production URL; an invalid lane is refused and an unknown one is
// not found.
func TestFactoryLaneIsServed(t *testing.T) {
	hub := NewHub(1000, "journal")
	hub.Publish(loadFactoryFixture(t))
	hub.SetStatus(Status{Source: "journal", Healthy: true, ObservedAt: liveFactoryNow, Window: "24h0m0s"})
	server := httptest.NewServer((&Server{Hub: hub, OuterLoop: true, ProductionURL: "https://heroes.example.test/"}).Handler())
	defer server.Close()
	get := func(query string) (*http.Response, []byte) {
		t.Helper()
		resp, err := http.Get(server.URL + "/api/factory" + query)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var raw strings.Builder
		buf := make([]byte, 4096)
		for {
			n, err := resp.Body.Read(buf)
			raw.Write(buf[:n])
			if err != nil {
				break
			}
		}
		return resp, []byte(raw.String())
	}
	resp, raw := get("?lane=" + url.QueryEscape("os-santiago/quarkus-super-heroes#2"))
	var one FactoryFlowDocument
	if err := json.Unmarshal(raw, &one); err != nil || resp.StatusCode != http.StatusOK || one.Version != FactoryVersion || one.Flow.Issue != 2 ||
		!one.OuterLoop || one.ProductionURL != "https://heroes.example.test/" || one.Flow.Progress.Total != 11 || one.Flow.Progress.StoppedAt != MilestoneVerified ||
		resp.Header.Get("Cache-Control") != "no-store" || one.Window.Source != "journal" {
		t.Fatalf("%d %+v %v", resp.StatusCode, one, err)
	}
	var all FactoryDocument
	if resp, raw := get(""); json.Unmarshal(raw, &all) != nil || resp.StatusCode != http.StatusOK || !all.OuterLoop || all.ProductionURL != "https://heroes.example.test/" || len(all.Flows[0].Milestones) != len(Milestones) {
		t.Fatalf("%d %+v", resp.StatusCode, all.Flows)
	}
	for _, bad := range []string{"?lane=", "?lane=x", "?lane=%3Cscript%3E", "?lane=a%2Fb%230", "?lane=work-item%2Fnope", "?lane=a&lane=b", "?lane=" + url.QueryEscape("os-santiago/quarkus-super-heroes#2") + "&lane=" + url.QueryEscape("os-santiago/quarkus-super-heroes#14"),
		"?lane=" + url.QueryEscape("os-santiago/quarkus-super-heroes#2x"), "?lane=" + url.QueryEscape("os-santiago/quarkus-super-heroes#2\n"),
		"?lane=" + url.QueryEscape("x/os-santiago/quarkus-super-heroes#2"), "?lane=" + url.QueryEscape("work-item/00000000-0000-4000-8000-000000000001/x"), "?lane=" + strings.Repeat("a", 230) + "%2Fb%231"} {
		if resp, _ := get(bad); resp.StatusCode != http.StatusBadRequest {
			t.Error("accepted", bad, resp.StatusCode)
		}
	}
	if resp, _ := get("?lane=" + url.QueryEscape("os-santiago/quarkus-super-heroes#99")); resp.StatusCode != http.StatusNotFound {
		t.Fatal("unknown lane", resp.StatusCode)
	}
	if resp, _ := get("?lane=" + url.QueryEscape("work-item/00000000-0000-4000-8000-000000000001")); resp.StatusCode != http.StatusNotFound {
		t.Fatal("unknown work item lane", resp.StatusCode)
	}
	// Without configuration: no production URL, the outer loop off.
	plain := httptest.NewServer((&Server{Hub: hub}).Handler())
	defer plain.Close()
	r, err := http.Get(plain.URL + "/api/factory?lane=" + url.QueryEscape("os-santiago/quarkus-super-heroes#14"))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	var bare map[string]any
	if json.NewDecoder(r.Body).Decode(&bare) != nil || bare["outerLoop"] != false || bare["productionUrl"] != nil {
		t.Fatalf("%+v", bare)
	}
}

func TestValidProductionURL(t *testing.T) {
	good := []string{"https://heroes.example.test", "http://10.0.0.5:30080/api/heroes", "https://villains.example.test/q/health?x=1", "https://h.example.test:65535/"}
	bad := []string{"", "javascript:alert(1)", "data:text/html,x", "//heroes.example.test", "heroes.example.test", "https://user:pass@heroes.example.test",
		"https://heroes.example.test/#frag", "https://heroes.example.test/#", "https://heroes.example.test/\"><script>", "ftp://heroes.example.test", "https:///path",
		"https://h/" + strings.Repeat("a", 520), "HTTPS://heroes.example.test", "Http://heroes.example.test", "https://h.example.test:65536/", "https://h.example.test:0/",
		"https://h.example.test:99999/", "https://hé.example.test/", "https://h\x00.example.test/", "https://h.example.test\\evil", "https://h.example.test/a\\b",
		"https://h.example.test/\u00e9", "https://h.example.test/\x7f", "https://h.example.test /", "https://h.example.test/`x`", "https://h.example.test?x", "http://[::1]:8080/"}
	good = append(good, "https://h.example.test/a%20b")
	bad = append(bad, "https://h.example.test/%zz", "https://h.example.test/%2")
	for _, ok := range good {
		if u, err := url.Parse(ok); !ValidProductionURL(ok) || err != nil || u.Host == "" || u.User != nil || u.Fragment != "" {
			t.Error("refused or not a URL with a host", ok)
		}
	}
	for _, no := range bad {
		if ValidProductionURL(no) {
			t.Error("accepted", no)
		}
	}
	// The chart's schema uses the same grammar, so a value the chart admits
	// never stops the console: the schema pattern is ProductionURLPattern
	// (or empty), and every value it admits the console accepts.
	raw, err := os.ReadFile("../../deploy/helm/ai-sdlc-k8s-runtime/values.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		Properties struct {
			Console struct {
				Properties struct {
					ProductionURL struct {
						Pattern   string `json:"pattern"`
						MaxLength int    `json:"maxLength"`
					} `json:"productionUrl"`
				} `json:"properties"`
			} `json:"console"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	s := schema.Properties.Console.Properties.ProductionURL
	if s.Pattern != "^$|"+ProductionURLPattern || s.MaxLength != 512 {
		t.Fatalf("chart schema %q differs from the console's grammar", s.Pattern)
	}
	chart := regexp.MustCompile(s.Pattern)
	for _, v := range append(append(append([]string{}, good...), bad...), "https://[:]/", "https://[1.2.3]/", "https://-/", "https://../", "https://h.example.test/%E2%82%AC", "http://[0:0:0:0:0:0:0:1]/x") {
		if v != "" && chart.MatchString(v) && len(v) <= s.MaxLength && !ValidProductionURL(v) {
			t.Error("the chart admits a value the console refuses", v)
		}
		if u, err := url.Parse(v); ValidProductionURL(v) && (err != nil || u.Host == "" || u.User != nil || u.Fragment != "") {
			t.Error("accepted a value that is not a URL with a host", v)
		}
	}
}

// The flow's own delivery reaches merged even when the merge belongs to a
// work item a newer one replaced. The milestones before it are not inferred:
// their events are in the window. Generating shows that the head started it
// (current: queued), and verified to pr-published, reached only by the
// replaced work item, stay pending.
func TestProgressDeliveryOfAReplacedWorkItem(t *testing.T) {
	b := newFB(t, 119).admitted().stage(1, "execution", C(), "").stage(1, "verification", C(), "").
		stage(1, "review", C(), "").stage(1, "publication", C(), "").
		add(time.Second, 1, "merge", "queued", flowevent.KindWaiting, "").add(time.Second, 1, "merge", "claim", flowevent.KindStarted, "")
	older := b.item
	b.item = "00000000-0000-4000-8000-000000000119"
	b.add(time.Second, 0, "intake", "observed", C(), "").
		add(time.Second, 0, "admission", "decision", C(), "", "decision", "accepted").
		add(time.Second, 1, "planning", "work-item", C(), "").
		add(time.Second, 1, "execution", "queued", flowevent.KindWaiting, "")
	b.item = older
	b.add(time.Minute, 1, "merge", "verdict", C(), "")
	f := flowWith(t, b.events, false)
	if f.Outcome != OutcomeDelivered || bar(f)[:7] != "rrcpppr" || !milestoneOf(t, f, MilestoneMerged).At.Equal(b.at) || f.Progress.Reached != 3 || strings.Contains(bar(f), "i") {
		t.Fatalf("%s %+v", bar(f), f.Progress)
	}
	// When the head has not queued its generation yet, generating was only
	// the replaced work item's: pending.
	var planned []flowevent.Event
	for _, e := range b.events {
		if !(e.WorkItem == "00000000-0000-4000-8000-000000000119" && e.Stage == "execution") {
			planned = append(planned, e)
		}
	}
	if g := flowWith(t, planned, false); bar(g)[:7] != "rrppppr" {
		t.Fatalf("%s %+v", bar(g), g.Progress)
	}
}

// A late verdict of the previous attempt, recorded after the repair
// started, does not reach a milestone of the repaired attempt.
func TestProgressLateVerdictOfThePreviousAttempt(t *testing.T) {
	b := newFB(t, 120).admitted().stage(1, "execution", C(), "").stage(1, "verification", C(), "").
		stage(1, "review", flowevent.KindFailed, "request-changes", "reason", "request-changes").
		add(time.Minute, 1, "review", "repair", flowevent.KindProgressed, "", "repair", "review", "status", "forwarded").
		add(time.Second, 2, "execution", "attempt", flowevent.KindRetried, "", "previousAttempt", "1", "repair", "review").
		add(time.Second, 1, "verification", "verdict", C(), "")
	if f := flowWith(t, b.events, false); bar(f)[:7] != "rrrcppp" {
		t.Fatalf("%s %+v", bar(f), f.Progress)
	}
}

// Outer-loop events neither decide nor extend a flow's v2 classification,
// and without the outer loop a running or failed outer stage shows nothing.
func TestOuterEventsLeaveTheV2ClassificationUnchanged(t *testing.T) {
	b := newFB(t, 121).admitted().stage(1, "execution", C(), "").delivered(1)
	before := flowWith(t, b.events, false)
	outerEvent(b, time.Minute, StageBuild, flowevent.KindStarted, "")
	outerEvent(b, time.Minute, StageBuild, flowevent.KindFailed, "image-push-failed")
	f := flowWith(t, b.events, false)
	if f.Outcome != OutcomeDelivered || f.Category != CategoryDelivered || f.Station != "merge" || f.Decided != before.Decided ||
		strings.Join(f.Path, ",") != strings.Join(before.Path, ",") || f.Interruptions != 0 {
		t.Fatalf("%+v", f)
	}
	if bar(f) != "rrrrrrrnnnn" || f.Progress != (FactoryProgress{Reached: 7, Total: 7}) {
		t.Fatalf("%s %+v", bar(f), f.Progress)
	}
	outerEvent(b, time.Minute, StageBuild, flowevent.KindRetried, "")
	if f := flowWith(t, b.events, false); bar(f) != "rrrrrrrnnnn" || f.Progress != (FactoryProgress{Reached: 7, Total: 7}) {
		t.Fatalf("%s %+v", bar(f), f.Progress)
	}
	if f := flowWith(t, b.events, true); bar(f) != "rrrrrrrcppp" || f.Progress.Current != MilestoneBuilt {
		t.Fatalf("%s %+v", bar(f), f.Progress)
	}
}

// outerEventFrom is outerEvent with its component and work item given.
func outerEventFrom(b *fb, dt time.Duration, component, item, stage, kind string) {
	outerEvent(b, dt, stage, kind, "")
	b.events[len(b.events)-1].Component, b.events[len(b.events)-1].WorkItem = component, item
}

// F1: outer events before the merge (an earlier cycle's build, or one
// recorded before this merge) never reach a milestone of this delivery.
func TestProgressOuterEventsCountOnlyAfterTheMerge(t *testing.T) {
	b := newFB(t, 130).admitted().stage(1, "execution", C(), "").stage(1, "verification", C(), "").stage(1, "review", C(), "").stage(1, "publication", C(), "")
	outerEvent(b, time.Second, StageBuild, flowevent.KindCompleted, "")
	outerEvent(b, time.Second, StageRelease, flowevent.KindCompleted, "")
	b.stage(1, "merge", C(), "")
	if f := flowWith(t, b.events, true); bar(f) != "rrrrrrrcppp" || f.Progress.Current != MilestoneBuilt || f.Progress.Reached != 7 {
		t.Fatalf("a pre-merge build counted: %s %+v", bar(f), f.Progress)
	}
	// A previous cycle's delivery run does not carry over to a reopened
	// issue's new delivery.
	r := newFB(t, 131).admitted().stage(1, "execution", C(), "").delivered(1)
	for _, stage := range []string{StageBuild, StageRelease, StageDeploy, StageProductionVerify} {
		outerEvent(r, time.Minute, stage, flowevent.KindCompleted, "")
	}
	r.add(time.Hour, 0, "intake", "observed", C(), "", "generation", "3").add(time.Second, 0, "admission", "decision", C(), "", "decision", "accepted")
	r.item = "00000000-0000-4000-8000-000000000131"
	r.add(time.Second, 1, "planning", "work-item", C(), "").stage(1, "execution", C(), "").delivered(1)
	if f := flowWith(t, r.events, true); bar(f) != "rrrrrrrcppp" || f.Progress.Reached != 7 {
		t.Fatalf("the previous cycle's run counted: %s %+v", bar(f), f.Progress)
	}
}

// F2: the newest delivery run decides the outer loop. A re-run that fails
// at build after a full delivery stops at built; a rebuild after a deploy
// failure is running at built, not stopped at deployed.
func TestProgressOuterLoopFollowsTheNewestRun(t *testing.T) {
	b := newFB(t, 132).admitted().stage(1, "execution", C(), "").delivered(1)
	for _, stage := range []string{StageBuild, StageRelease, StageDeploy, StageProductionVerify} {
		outerEvent(b, time.Minute, stage, flowevent.KindCompleted, "")
	}
	if f := flowWith(t, b.events, true); f.Progress.Reached != 11 {
		t.Fatalf("%s %+v", bar(f), f.Progress)
	}
	outerEvent(b, time.Minute, StageBuild, flowevent.KindStarted, "")
	outerEvent(b, time.Minute, StageBuild, flowevent.KindFailed, "image-push-failed")
	f := flowWith(t, b.events, true)
	if bar(f) != "rrrrrrrfppp" || f.Progress != (FactoryProgress{Reached: 7, Total: 11, StoppedAt: MilestoneBuilt, Cause: "image-push-failed", Revision: "0123456789ab", Module: "rest-heroes"}) {
		t.Fatalf("a failed re-run still reads delivered to production: %s %+v", bar(f), f.Progress)
	}

	d := newFB(t, 133).admitted().stage(1, "execution", C(), "").delivered(1)
	outerEvent(d, time.Minute, StageBuild, flowevent.KindCompleted, "")
	outerEvent(d, time.Minute, StageRelease, flowevent.KindCompleted, "")
	outerEvent(d, time.Minute, StageDeploy, flowevent.KindFailed, "rollout-failed")
	if f := flowWith(t, d.events, true); bar(f) != "rrrrrrrrrfp" || f.Progress.StoppedAt != MilestoneDeployed {
		t.Fatalf("%s %+v", bar(f), f.Progress)
	}
	// A rebuild: a new attempt's pipeline at build.
	deliveryEvent(d, time.Minute, "rest-heroes", "0123456789ab", StageBuild, OuterStepPipeline, flowevent.KindStarted, "")
	d.events[len(d.events)-1].Attempt = 2
	f = flowWith(t, d.events, true)
	if bar(f) != "rrrrrrrcppp" || f.Progress != (FactoryProgress{Reached: 7, Total: 11, Current: MilestoneBuilt, Revision: "0123456789ab"}) {
		t.Fatalf("a running rebuild reads stopped: %s %+v", bar(f), f.Progress)
	}
	outerEvent(d, time.Minute, StageBuild, flowevent.KindCompleted, "")
	outerEvent(d, time.Minute, StageRelease, flowevent.KindStarted, "")
	f = flowWith(t, d.events, true)
	if bar(f) != "rrrrrrrrcpp" || !milestoneOf(t, f, MilestoneBuilt).At.Equal(d.events[len(d.events)-2].Time) {
		t.Fatalf("built is not the rebuild's: %s %+v", bar(f), f.Milestones[7])
	}
}

// F3: a milestone whose own event is in the window but only started is not
// inferred: it shows current.
func TestProgressStartedMilestoneIsNotInferred(t *testing.T) {
	b := newFB(t, 134).admitted().stage(1, "execution", C(), "").stage(1, "verification", C(), "").stage(1, "review", C(), "")
	var events []flowevent.Event
	for _, e := range b.events {
		if !(e.Stage == "verification" && e.Step == "verdict") {
			events = append(events, e)
		}
	}
	f := flowWith(t, events, false)
	if m := milestoneOf(t, f, MilestoneVerified); bar(f)[:7] != "rrrcrpp" || m.Inferred || m.At != nil || f.Progress.Current != MilestoneVerified {
		t.Fatalf("%s %+v", bar(f), m)
	}
	// Without any verification event in the window, it is inferred.
	var none []flowevent.Event
	for _, e := range b.events {
		if e.Stage != "verification" {
			none = append(none, e)
		}
	}
	if g := flowWith(t, none, false); bar(g)[:7] != "rrrircp" {
		t.Fatalf("%s %+v", bar(g), g.Progress)
	}
}

// F4: outer-stage events count only from delivery-controller and only for
// the lineage head (or without a work item).
func TestProgressOuterEventsOnlyFromDeliveryControllerAndTheHead(t *testing.T) {
	b := newFB(t, 135).admitted().stage(1, "execution", C(), "").delivered(1)
	outerEventFrom(b, time.Minute, "worker", b.item, StageBuild, flowevent.KindCompleted)
	outerEventFrom(b, time.Minute, "release-manager", "", StageRelease, flowevent.KindFailed)
	outerEventFrom(b, time.Minute, ComponentDeliveryController, "00000000-0000-4000-8000-000000000999", StageBuild, flowevent.KindFailed)
	if f := flowWith(t, b.events, true); bar(f) != "rrrrrrrcppp" || f.Progress.Current != MilestoneBuilt {
		t.Fatalf("a foreign outer event counted: %s %+v", bar(f), f.Progress)
	}
	outerEventFrom(b, time.Minute, ComponentDeliveryController, "", StageBuild, flowevent.KindCompleted)
	if f := flowWith(t, b.events, true); bar(f) != "rrrrrrrrcpp" {
		t.Fatalf("a delivery-controller event without a work item did not count: %s", bar(f))
	}
}

// F5: the repair badge keeps only a contract name.
func TestProgressRepairBadgeIsAName(t *testing.T) {
	b := newFB(t, 136).admitted().stage(1, "execution", C(), "").stage(1, "verification", flowevent.KindFailed, "comparison-failed").
		add(time.Minute, 1, "verification", "repair", flowevent.KindProgressed, "", "status", "forwarded").
		add(time.Second, 2, "execution", "attempt", flowevent.KindRetried, "", "previousAttempt", "1", "repair", "Verification:X")
	if f := flowWith(t, b.events, false); f.Progress.Attempt != 2 || f.Progress.Repair != "" {
		t.Fatalf("%+v", f.Progress)
	}
}

// The outer loop is never inferred: its run lies after the merge, inside
// the window. A milestone the run skipped stays the current one.
func TestProgressOuterInference(t *testing.T) {
	b := newFB(t, 137).admitted().stage(1, "execution", C(), "").delivered(1)
	outerEvent(b, time.Minute, StageRelease, flowevent.KindCompleted, "")
	if f := flowWith(t, b.events, true); bar(f) != "rrrrrrrcppp" || f.Progress.Current != MilestoneBuilt {
		t.Fatalf("%s %+v", bar(f), f.Progress)
	}
	// A deploy refusal after a build without a release: released is
	// pending, not inferred.
	s := newFB(t, 138).admitted().stage(1, "execution", C(), "").delivered(1)
	outerEvent(s, time.Minute, StageBuild, flowevent.KindCompleted, "")
	outerEvent(s, time.Minute, StageDeploy, flowevent.KindFailed, "rollout-failed")
	if f := flowWith(t, s.events, true); bar(f) != "rrrrrrrrpfp" || f.Progress.StoppedAt != MilestoneDeployed {
		t.Fatalf("%s %+v", bar(f), f.Progress)
	}
}

const (
	revA = "aaaaaaaaaaaa"
	revB = "bbbbbbbbbbbb"
)

func moduleOf(t *testing.T, f FactoryFlow, name string) FactoryModule {
	t.Helper()
	for _, m := range f.Modules {
		if m.Module == name {
			return m
		}
	}
	t.Fatal("no module", name, f.Modules)
	return FactoryModule{}
}

// N1: each module of the newest run is a run of its own and the flow shows
// the worst: a milestone is reached only once every module reached it, and
// a failed module stops the bar with its name.
func TestProgressOuterModulesWorstState(t *testing.T) {
	b := newFB(t, 140).admitted().stage(1, "execution", C(), "").delivered(1)
	deliver(b, "rest-heroes", revA, 10)
	deliver(b, "rest-villains", revA, 8)
	deliveryEvent(b, time.Second, "rest-villains", revA, StageDeploy, "rollout", flowevent.KindProgressed, "")
	f := flowWith(t, b.events, true)
	if bar(f) != "rrrrrrrrrcp" || f.Progress.Current != MilestoneDeployed || f.Progress.Revision != revA {
		t.Fatalf("a milestone one module has not reached reads reached: %s %+v", bar(f), f.Progress)
	}
	if h, v := moduleOf(t, f, "rest-heroes"), moduleOf(t, f, "rest-villains"); h.State != MilestoneReached || h.Milestone != MilestoneProductionVerified ||
		v.State != MilestoneCurrent || v.Milestone != MilestoneDeployed {
		t.Fatalf("%+v", f.Modules)
	}
	deliveryEvent(b, time.Second, "rest-villains", revA, StageDeploy, OuterStepVerdict, flowevent.KindFailed, "rollout-failed")
	f = flowWith(t, b.events, true)
	want := FactoryProgress{Reached: 9, Total: 11, StoppedAt: MilestoneDeployed, Cause: "rollout-failed", Revision: revA, Module: "rest-villains"}
	if bar(f) != "rrrrrrrrrfp" || f.Progress != want || milestoneOf(t, f, MilestoneDeployed).Module != "rest-villains" {
		t.Fatalf("%s %+v", bar(f), f.Progress)
	}
	if v := moduleOf(t, f, "rest-villains"); v.State != MilestoneFailed || v.Milestone != MilestoneDeployed || v.Diagnostic != "rollout-failed" || v.At == nil {
		t.Fatalf("%+v", v)
	}
	if moduleOf(t, f, "rest-heroes").State != MilestoneReached {
		t.Fatalf("%+v", f.Modules)
	}
	// Without the outer loop no module is reported.
	if g := flowWith(t, b.events, false); g.Modules != nil || g.Progress.Revision != "" {
		t.Fatalf("%+v", g.Modules)
	}
}

// N2: only a verdict reaches or stops a milestone; a progress step that
// failed is still progress.
func TestProgressOuterOnlyVerdictsDecide(t *testing.T) {
	b := newFB(t, 141).admitted().stage(1, "execution", C(), "").delivered(1)
	deliveryEvent(b, time.Second, "rest-heroes", revA, StageBuild, "pipeline", flowevent.KindStarted, "")
	deliveryEvent(b, time.Second, "rest-heroes", revA, StageBuild, "push", flowevent.KindFailed, "push-retry")
	deliveryEvent(b, time.Second, "rest-heroes", revA, StageBuild, "push", flowevent.KindCompleted, "")
	if f := flowWith(t, b.events, true); bar(f) != "rrrrrrrcppp" || f.Progress.StoppedAt != "" {
		t.Fatalf("a progress step decided a milestone: %s %+v", bar(f), f.Progress)
	}
}

// N2: a rollback after a failed smoke check blocks deployed while it runs
// and stops there once it ended, with its cause and module.
func TestProgressRollbackAfterAFailure(t *testing.T) {
	b := newFB(t, 142).admitted().stage(1, "execution", C(), "").delivered(1)
	deliver(b, "rest-heroes", revA, 10)
	deliver(b, "rest-villains", revA, 9)
	deliveryEvent(b, time.Second, "rest-villains", revA, StageProductionVerify, "smoke", flowevent.KindProgressed, "")
	deliveryEvent(b, time.Second, "rest-villains", revA, StageProductionVerify, OuterStepVerdict, flowevent.KindFailed, "smoke-failed")
	if f := flowWith(t, b.events, true); f.Progress.StoppedAt != MilestoneProductionVerified || f.Progress.Cause != "smoke-failed" || f.Progress.Module != "rest-villains" {
		t.Fatalf("%s %+v", bar(f), f.Progress)
	}
	deliveryEvent(b, time.Second, "rest-villains", revA, StageDeploy, OuterStepRollback, flowevent.KindStarted, "")
	f := flowWith(t, b.events, true)
	m := milestoneOf(t, f, MilestoneDeployed)
	if bar(f) != "rrrrrrrrrbp" || m.State != MilestoneBlocked || m.Diagnostic != OuterStepRollback || m.Module != "rest-villains" || f.Progress.Reached != 9 ||
		m.At == nil || !m.At.Equal(b.at) {
		t.Fatalf("a running rollback reads running or reached: %s %+v %+v", bar(f), m, f.Progress)
	}
	deliveryEvent(b, time.Second, "rest-villains", revA, StageDeploy, OuterStepRollback, flowevent.KindCompleted, DiagnosticRolledBack)
	f = flowWith(t, b.events, true)
	want := FactoryProgress{Reached: 9, Total: 11, StoppedAt: MilestoneDeployed, Cause: DiagnosticRolledBack, Revision: revA, Module: "rest-villains"}
	if bar(f) != "rrrrrrrrrsp" || f.Progress != want {
		t.Fatalf("%s %+v", bar(f), f.Progress)
	}
	// An uncertain rollback stops with its own cause.
	deliveryEvent(b, time.Second, "rest-villains", revA, StageDeploy, OuterStepRollback, flowevent.KindStoppedSafely, DiagnosticRollbackUncertain)
	if f := flowWith(t, b.events, true); f.Progress.Cause != DiagnosticRollbackUncertain || f.Progress.StoppedAt != MilestoneDeployed {
		t.Fatalf("%+v", f.Progress)
	}
}

// N2: a rollback after full production undoes deployed and
// production-verified.
func TestProgressRollbackAfterFullProduction(t *testing.T) {
	b := newFB(t, 143).admitted().stage(1, "execution", C(), "").delivered(1)
	deliver(b, "rest-heroes", revA, 10)
	deliver(b, "rest-villains", revA, 10)
	if f := flowWith(t, b.events, true); f.Progress.Reached != 11 {
		t.Fatalf("%s %+v", bar(f), f.Progress)
	}
	deliveryEvent(b, time.Minute, "rest-heroes", revA, StageDeploy, OuterStepRollback, flowevent.KindCompleted, DiagnosticRolledBack)
	f := flowWith(t, b.events, true)
	if bar(f) != "rrrrrrrrrsp" || f.Progress.Cause != DiagnosticRolledBack || f.Progress.Module != "rest-heroes" || f.Progress.Reached != 9 {
		t.Fatalf("%s %+v", bar(f), f.Progress)
	}
}

// N3: runs are ordered by their revision's first event; an older run's
// superseded stop that arrives after the newer build is neither progress
// nor a stop.
func TestProgressSupersededRunAfterANewerBuild(t *testing.T) {
	b := newFB(t, 144).admitted().stage(1, "execution", C(), "").delivered(1)
	deliver(b, "rest-heroes", revA, 8)
	deliveryEvent(b, time.Second, "rest-heroes", revB, StageBuild, "pipeline", flowevent.KindStarted, "")
	deliveryEvent(b, time.Second, "rest-heroes", revA, StageDeploy, OuterStepVerdict, flowevent.KindStoppedSafely, DiagnosticSuperseded)
	f := flowWith(t, b.events, true)
	if bar(f) != "rrrrrrrcppp" || f.Progress != (FactoryProgress{Reached: 7, Total: 11, Current: MilestoneBuilt, Revision: revB}) {
		t.Fatalf("%s %+v", bar(f), f.Progress)
	}
	// G3: the newest run superseded with no carrying run on the lane yet:
	// neither a stop nor progress, every outer milestone pending.
	deliveryEvent(b, time.Second, "rest-heroes", revB, StageBuild, OuterStepVerdict, flowevent.KindStoppedSafely, DiagnosticSuperseded)
	f = flowWith(t, b.events, true)
	if bar(f) != "rrrrrrrpppp" || f.Progress != (FactoryProgress{Reached: 7, Total: 11, Revision: revB, Superseded: true}) ||
		moduleOf(t, f, "rest-heroes").Diagnostic != DiagnosticSuperseded {
		t.Fatalf("%s %+v %+v", bar(f), f.Progress, f.Modules)
	}
}

// N4: an outer event at the merge instant counts.
func TestProgressOuterEventAtTheMergeInstant(t *testing.T) {
	b := newFB(t, 145).admitted().stage(1, "execution", C(), "").delivered(1)
	deliveryEvent(b, 0, "rest-heroes", revA, StageBuild, OuterStepVerdict, flowevent.KindCompleted, "")
	if f := flowWith(t, b.events, true); bar(f) != "rrrrrrrrcpp" {
		t.Fatalf("%s %+v", bar(f), f.Progress)
	}
}

// A deploy started after a build without a release: released is the
// current milestone and deployed stays pending (one current only).
func TestProgressDeployWithoutRelease(t *testing.T) {
	b := newFB(t, 146).admitted().stage(1, "execution", C(), "").delivered(1)
	deliveryEvent(b, time.Second, "rest-heroes", revA, StageBuild, OuterStepVerdict, flowevent.KindCompleted, "")
	deliveryEvent(b, time.Second, "rest-heroes", revA, StageDeploy, "patch", flowevent.KindStarted, "")
	f := flowWith(t, b.events, true)
	if bar(f) != "rrrrrrrrcpp" || f.Progress.Current != MilestoneReleased || strings.Count(bar(f), "c") != 1 {
		t.Fatalf("%s %+v", bar(f), f.Progress)
	}
}

// N1: of two stopped modules the bar stops at the earlier milestone.
func TestProgressOuterEarliestStopWins(t *testing.T) {
	b := newFB(t, 147).admitted().stage(1, "execution", C(), "").delivered(1)
	deliver(b, "rest-heroes", revA, 8)
	deliveryEvent(b, time.Second, "rest-heroes", revA, StageDeploy, OuterStepVerdict, flowevent.KindFailed, "rollout-failed")
	deliveryEvent(b, time.Second, "rest-villains", revA, StageBuild, OuterStepVerdict, flowevent.KindFailed, "image-push-failed")
	f := flowWith(t, b.events, true)
	if bar(f) != "rrrrrrrfppp" || f.Progress.Module != "rest-villains" || f.Progress.Cause != "image-push-failed" {
		t.Fatalf("%s %+v", bar(f), f.Progress)
	}
	// G4: an event whose revision is outside the contract's form is ignored.
	c := newFB(t, 148).admitted().stage(1, "execution", C(), "").delivered(1)
	deliveryEvent(c, time.Second, "rest-heroes", "NOT-A-SHA", StageBuild, OuterStepVerdict, flowevent.KindCompleted, "")
	if g := flowWith(t, c.events, true); g.Progress.Revision != "" || bar(g) != "rrrrrrrcppp" {
		t.Fatalf("%s %+v", bar(g), g.Progress)
	}
}

// N5: two milestones the head started but did not reach: the first is the
// current one, the second pending; a block keeps its place.
func TestProgressOneCurrentOnly(t *testing.T) {
	b := newFB(t, 149).admitted().stage(1, "execution", C(), "").stage(1, "verification", C(), "").stage(1, "review", C(), "").stage(1, "publication", C(), "")
	var events []flowevent.Event
	for _, e := range b.events {
		if !((e.Stage == "verification" || e.Stage == "review") && e.Step == "verdict") {
			events = append(events, e)
		}
	}
	f := flowWith(t, events, false)
	if bar(f)[:7] != "rrrcprp" || f.Progress.Current != MilestoneVerified || strings.Count(bar(f), "c") != 1 {
		t.Fatalf("%s %+v", bar(f), f.Progress)
	}
	k := newFB(t, 150).admitted().stage(1, "execution", C(), "").stage(1, "verification", C(), "").stage(1, "review", C(), "").
		add(time.Second, 1, "publication", "queued", flowevent.KindWaiting, "").add(time.Second, 1, "publication", "claim", flowevent.KindStarted, "").
		add(time.Minute, 1, "publication", "lease", flowevent.KindBlocked, "lease-lapsed")
	var blocked []flowevent.Event
	for _, e := range k.events {
		if !(e.Stage == "verification" && e.Step == "verdict") {
			blocked = append(blocked, e)
		}
	}
	g := flowWith(t, blocked, false)
	if bar(g)[:7] != "rrrprbp" || g.Progress.Current != MilestonePRPublished || milestoneOf(t, g, MilestonePRPublished).Diagnostic != "lease-lapsed" {
		t.Fatalf("%s %+v", bar(g), g.Progress)
	}
}

// N1: a module that stops does not make the milestones before its stop
// reached for the other modules.
func TestProgressOuterStopDoesNotReachForOtherModules(t *testing.T) {
	b := newFB(t, 151).admitted().stage(1, "execution", C(), "").delivered(1)
	deliver(b, "rest-heroes", revA, 7)
	deliver(b, "rest-villains", revA, 8)
	deliveryEvent(b, time.Second, "rest-villains", revA, StageDeploy, OuterStepVerdict, flowevent.KindFailed, "rollout-failed")
	f := flowWith(t, b.events, true)
	if bar(f) != "rrrrrrrrpfp" || f.Progress.Reached != 8 || f.Progress.Module != "rest-villains" {
		t.Fatalf("%s %+v", bar(f), f.Progress)
	}
}

// Review follow-ups: same-instant ordering, a delivered flow without its
// start, a module diagnostic after a retry, the active block and its time,
// and the decided event of a flow in progress.
func TestProgressReviewFollowUps(t *testing.T) {
	// A verdict and its run's start at the same instant, in either id order.
	for _, order := range [][2]string{{"pipeline", OuterStepVerdict}, {OuterStepVerdict, "pipeline"}} {
		b := newFB(t, 160).admitted().stage(1, "execution", C(), "").delivered(1)
		for i, step := range order {
			kind := flowevent.KindStarted
			if step == OuterStepVerdict {
				kind = flowevent.KindCompleted
			}
			dt := time.Second
			if i == 1 {
				dt = 0
			}
			deliveryEvent(b, dt, "rest-heroes", revA, StageBuild, step, kind, "")
		}
		if f := flowWith(t, b.events, true); bar(f) != "rrrrrrrrcpp" {
			t.Fatalf("order %v: %s", order, bar(f))
		}
	}
	// Only the publication and merge verdicts are retained.
	d := newFB(t, 161).admitted().stage(1, "execution", C(), "").delivered(1)
	var tail []flowevent.Event
	for _, e := range d.events {
		if e.Step == "verdict" && (e.Stage == "publication" || e.Stage == "merge") {
			tail = append(tail, e)
		}
	}
	if f := flowWith(t, tail, false); f.Outcome != OutcomeDelivered || milestoneOf(t, f, MilestonePRPublished).State != MilestoneReached || f.Progress.Reached != 7 {
		t.Fatalf("%s %+v", bar(f), f.Progress)
	}
	// A deploy retried after its failure no longer reports the failure.
	r := newFB(t, 162).admitted().stage(1, "execution", C(), "").delivered(1)
	deliver(r, "rest-heroes", revA, 8)
	deliveryEvent(r, time.Second, "rest-heroes", revA, StageDeploy, OuterStepVerdict, flowevent.KindFailed, "rollout-failed")
	deliveryEvent(r, time.Second, "rest-heroes", revA, StageDeploy, "patch", flowevent.KindRetried, "")
	if f := flowWith(t, r.events, true); moduleOf(t, f, "rest-heroes").Diagnostic != "" || f.Progress.Current != MilestoneDeployed {
		t.Fatalf("%+v %+v", f.Modules, f.Progress)
	}
	// The block that holds the flow, not a replaced work item's late one,
	// with its time and attempt.
	k := newFB(t, 163).admitted().add(time.Second, 1, "execution", "queued", flowevent.KindWaiting, "")
	older := k.item
	k.item = "00000000-0000-4000-8000-000000000163"
	k.add(time.Second, 0, "admission", "decision", C(), "", "decision", "accepted").
		add(time.Second, 1, "planning", "work-item", C(), "").add(time.Second, 1, "execution", "queued", flowevent.KindWaiting, "").
		add(time.Second, 1, "execution", "claim", flowevent.KindStarted, "").add(time.Minute, 1, "execution", "lease", flowevent.KindBlocked, "lease-lapsed")
	blockedAt := k.at
	k.item = older
	k.add(time.Minute, 1, "execution", "stop", flowevent.KindQuarantined, "cleanup-uncertain")
	f := flowWith(t, k.events, false)
	if m := milestoneOf(t, f, MilestoneGenerating); f.State != "blocked" || m.State != MilestoneBlocked || m.Diagnostic != "lease-lapsed" || m.At == nil || !m.At.Equal(blockedAt) || m.Attempt != 1 {
		t.Fatalf("%s %+v", bar(f), m)
	}
	// A flow in progress is decided by its own newest event, not an outer one.
	o := newFB(t, 164).admitted().add(time.Second, 1, "execution", "queued", flowevent.KindWaiting, "")
	own := o.events[len(o.events)-1]
	outerEvent(o, time.Minute, StageBuild, flowevent.KindStarted, "")
	if f := flowWith(t, o.events, true); f.Outcome != OutcomeInProgress || f.Decided.ID != own.ID {
		t.Fatalf("%+v", f.Decided)
	}
}

// More review follow-ups: a stop and its run's start at the same instant;
// a lane block while work runs; a work item planned as blocked.
func TestProgressBlocksAndSameInstantStops(t *testing.T) {
	for _, order := range [][2]string{{"pipeline", OuterStepVerdict}, {OuterStepVerdict, "pipeline"}} {
		b := newFB(t, 165).admitted().stage(1, "execution", C(), "").delivered(1)
		for i, step := range order {
			kind, dt := flowevent.KindStarted, time.Second
			if step == OuterStepVerdict {
				kind = flowevent.KindFailed
			}
			if i == 1 {
				dt = 0
			}
			deliveryEvent(b, dt, "rest-heroes", revA, StageBuild, step, kind, "image-push-failed")
		}
		if f := flowWith(t, b.events, true); f.Progress.StoppedAt != MilestoneBuilt {
			t.Fatalf("order %v: %s %+v", order, bar(f), f.Progress)
		}
	}
	w := newFB(t, 166).admitted().add(time.Second, 1, "execution", "queued", flowevent.KindWaiting, "").add(time.Second, 1, "execution", "claim", flowevent.KindStarted, "").
		add(time.Minute, 0, "admission", "decision", flowevent.KindBlocked, "needs-clarification", "decision", "needs-clarification")
	if f := flowWith(t, w.events, false); f.State != "blocked" || milestoneOf(t, f, MilestoneGenerating).Diagnostic != "needs-clarification" {
		t.Fatalf("%s %+v", bar(f), f.Milestones[2])
	}
	pl := newFB(t, 167).add(0, 0, "intake", "observed", C(), "").add(time.Second, 0, "admission", "decision", C(), "", "decision", "accepted").
		add(time.Second, 1, "planning", "work-item", C(), "", "status", "blocked")
	if f := flowWith(t, pl.events, false); f.State != "blocked" || milestoneOf(t, f, MilestoneGenerating).At == nil || !milestoneOf(t, f, MilestoneGenerating).At.Equal(pl.at) {
		t.Fatalf("%s %+v", bar(f), f.Milestones[2])
	}
}

// planRun emits a revision's run-start event naming its modules.
func planRun(b *fb, revision, modules string) {
	rawDelivery(b, time.Second, "", revision, StageBuild, OuterStepPlan, flowevent.KindStarted, "")
	count := strconv.Itoa(len(strings.Split(modules, ":")))
	b.events[len(b.events)-1].Attributes = map[string]string{AttributeRevision: revision, AttributeModules: modules, AttributeModuleCount: count}
}

// G1: the run-start event names the expected modules; one that has not
// emitted yet keeps every milestone from being reached.
func TestProgressExpectedModules(t *testing.T) {
	b := newFB(t, 170).admitted().stage(1, "execution", C(), "").delivered(1)
	planRun(b, revA, "rest-heroes:rest-villains")
	deliver(b, "rest-heroes", revA, 10)
	f := flowWith(t, b.events, true)
	if bar(f) != "rrrrrrrcppp" || f.Progress.Current != MilestoneBuilt || len(f.Modules) != 2 {
		t.Fatalf("one module read as the whole run: %s %+v %+v", bar(f), f.Progress, f.Modules)
	}
	if v := moduleOf(t, f, "rest-villains"); v.State != MilestoneCurrent || v.Milestone != MilestoneBuilt {
		t.Fatalf("%+v", v)
	}
	deliver(b, "rest-villains", revA, 10)
	if f := flowWith(t, b.events, true); f.Progress.Reached != 11 {
		t.Fatalf("%s %+v", bar(f), f.Progress)
	}
	// An invalid list is no plan: never a fallback to the emitted modules.
	c := newFB(t, 171).admitted().stage(1, "execution", C(), "").delivered(1)
	planRun(c, revA, "rest-heroes:Rest_Villains")
	deliver(c, "rest-heroes", revA, 10)
	if f := flowWith(t, c.events, true); f.Progress.Reached != 7 || !f.Progress.PlanUnknown {
		t.Fatalf("%s %+v %+v", bar(f), f.Progress, f.Modules)
	}
	// The run-start event alone: the run is at built.
	d := newFB(t, 172).admitted().stage(1, "execution", C(), "").delivered(1)
	planRun(d, revA, "rest-heroes")
	if f := flowWith(t, d.events, true); bar(f) != "rrrrrrrcppp" || f.Progress.Revision != revA {
		t.Fatalf("%s %+v", bar(f), f.Progress)
	}
}

// G2: only a retry the contract names clears a stop or block.
func TestProgressOnlyNamedRetriesClearAStop(t *testing.T) {
	failedDeploy := func(issue int) *fb {
		b := newFB(t, issue).admitted().stage(1, "execution", C(), "").delivered(1)
		deliver(b, "rest-heroes", revA, 8)
		deliveryEvent(b, time.Second, "rest-heroes", revA, StageDeploy, OuterStepVerdict, flowevent.KindFailed, "rollout-failed")
		return b
	}
	stopped := func(b *fb, what string) {
		t.Helper()
		if f := flowWith(t, b.events, true); f.Progress.StoppedAt != MilestoneDeployed || f.Progress.Cause != "rollout-failed" {
			t.Fatalf("%s cleared the stop: %s %+v", what, bar(f), f.Progress)
		}
	}
	b := failedDeploy(173)
	deliveryEvent(b, time.Second, "rest-heroes", revA, StageProductionVerify, "smoke", flowevent.KindWaiting, "")
	stopped(b, "a smoke wait")
	deliveryEvent(b, time.Second, "rest-heroes", revA, StageDeploy, "rollout", flowevent.KindStarted, "")
	stopped(b, "a rollout start")
	deliveryEvent(b, time.Second, "rest-heroes", revA, StageProductionVerify, "smoke", flowevent.KindRetried, "")
	stopped(b, "a retry after the stop's stage")
	deliveryEvent(b, time.Second, "rest-heroes", revA, StageBuild, OuterStepPipeline, flowevent.KindStarted, "")
	stopped(b, "a pipeline start of the same attempt")
	deliveryEvent(b, time.Second, "rest-heroes", revA, StageDeploy, "patch", flowevent.KindRetried, "")
	if f := flowWith(t, b.events, true); f.Progress.StoppedAt != "" || f.Progress.Current != MilestoneDeployed {
		t.Fatalf("a deploy retry did not clear the stop: %s %+v", bar(f), f.Progress)
	}
	// A build cleanup wait after a build failure does not clear it.
	c := newFB(t, 174).admitted().stage(1, "execution", C(), "").delivered(1)
	deliveryEvent(c, time.Second, "rest-heroes", revA, StageBuild, OuterStepVerdict, flowevent.KindFailed, "build-failed")
	deliveryEvent(c, time.Second, "rest-heroes", revA, StageBuild, "cleanup", flowevent.KindWaiting, "")
	if f := flowWith(t, c.events, true); f.Progress.StoppedAt != MilestoneBuilt {
		t.Fatalf("%s %+v", bar(f), f.Progress)
	}
	// A new attempt's pipeline does.
	deliveryEvent(c, time.Second, "rest-heroes", revA, StageBuild, OuterStepPipeline, flowevent.KindStarted, "")
	c.events[len(c.events)-1].Attempt = 2
	if f := flowWith(t, c.events, true); f.Progress.StoppedAt != "" || f.Progress.Current != MilestoneBuilt || f.Attempts != 1 || f.Progress.Attempt != 0 {
		t.Fatalf("%s %+v attempts %d", bar(f), f.Progress, f.Attempts)
	}
	// A rollout start during a rollback keeps deployed blocked.
	r := failedDeploy(175)
	deliveryEvent(r, time.Second, "rest-heroes", revA, StageDeploy, OuterStepRollback, flowevent.KindStarted, "")
	deliveryEvent(r, time.Second, "rest-heroes", revA, StageDeploy, "rollout", flowevent.KindStarted, "")
	if f := flowWith(t, r.events, true); milestoneOf(t, f, MilestoneDeployed).State != MilestoneBlocked {
		t.Fatalf("%s %+v", bar(f), f.Progress)
	}
	// A quarantined rollback stops with its own diagnostic.
	deliveryEvent(r, time.Second, "rest-heroes", revA, StageDeploy, OuterStepRollback, flowevent.KindQuarantined, "recovery-failed")
	if f := flowWith(t, r.events, true); f.Progress.StoppedAt != MilestoneDeployed || f.Progress.Cause != "recovery-failed" {
		t.Fatalf("%s %+v", bar(f), f.Progress)
	}
}

// G3: a superseded run is followed by the carrying run when it shows on
// the lane.
func TestProgressCarryingRunDecides(t *testing.T) {
	b := newFB(t, 176).admitted().stage(1, "execution", C(), "").delivered(1)
	deliver(b, "rest-heroes", revA, 7)
	deliveryEvent(b, time.Second, "rest-heroes", revA, StageRelease, OuterStepVerdict, flowevent.KindStoppedSafely, DiagnosticSuperseded)
	if f := flowWith(t, b.events, true); !f.Progress.Superseded || bar(f) != "rrrrrrrpppp" || f.Progress.StoppedAt != "" || f.Progress.Current != "" {
		t.Fatalf("%s %+v", bar(f), f.Progress)
	}
	// The carrying revision's run on this lane (no work item, carries A).
	planRun(b, revB, "rest-heroes")
	b.events[len(b.events)-1].WorkItem = ""
	deliver(b, "rest-heroes", revB, 8)
	if f := flowWith(t, b.events, true); f.Progress.Superseded || bar(f) != "rrrrrrrrrcp" || f.Progress.Revision != revB {
		t.Fatalf("%s %+v", bar(f), f.Progress)
	}
}

// G4: events without a valid revision or module are ignored (the
// run-start event needs no module); revisions whose first events share an
// instant are ordered by event id.
func TestProgressRevisionRules(t *testing.T) {
	b := newFB(t, 177).admitted().stage(1, "execution", C(), "").delivered(1)
	deliveryEvent(b, time.Second, "", revA, StageBuild, OuterStepVerdict, flowevent.KindFailed, "build-failed")
	deliveryEvent(b, time.Second, "rest-heroes", "", StageBuild, OuterStepVerdict, flowevent.KindFailed, "build-failed")
	deliveryEvent(b, time.Second, "Rest Heroes", revA, StageBuild, OuterStepVerdict, flowevent.KindFailed, "build-failed")
	deliveryEvent(b, time.Second, "rest-heroes", "0123456789abcdef", StageBuild, OuterStepVerdict, flowevent.KindFailed, "build-failed")
	if f := flowWith(t, b.events, true); bar(f) != "rrrrrrrcppp" || f.Progress.StoppedAt != "" || f.Progress.Revision != "" || f.Modules != nil {
		t.Fatalf("an invalid outer event counted: %s %+v", bar(f), f.Progress)
	}
	for _, ids := range [][2]string{{"000000000000000000000001", "000000000000000000000002"}, {"000000000000000000000002", "000000000000000000000001"}} {
		c := newFB(t, 178).admitted().stage(1, "execution", C(), "").delivered(1)
		deliveryEvent(c, time.Second, "rest-heroes", revA, StageBuild, OuterStepVerdict, flowevent.KindCompleted, "")
		c.events[len(c.events)-1].ID = ids[0]
		deliveryEvent(c, 0, "rest-heroes", revB, StageBuild, OuterStepVerdict, flowevent.KindFailed, "build-failed")
		c.events[len(c.events)-1].ID = ids[1]
		want := revB
		if ids[0] > ids[1] {
			want = revA
		}
		if f := flowWith(t, c.events, true); f.Progress.Revision != want {
			t.Fatalf("ids %v: %+v", ids, f.Progress)
		}
	}
}

// G1 and G2 edges: only the exact run-start event names modules, and a
// pipeline start counts as a retry only at build.
func TestProgressContractEdges(t *testing.T) {
	b := newFB(t, 179).admitted().stage(1, "execution", C(), "").delivered(1)
	for _, ev := range []struct{ stage, kind string }{{StageBuild, flowevent.KindCompleted}, {StageRelease, flowevent.KindStarted}} {
		deliveryEvent(b, time.Second, "", revA, ev.stage, OuterStepPlan, ev.kind, "")
		b.events[len(b.events)-1].Attributes = map[string]string{AttributeRevision: revA, AttributeModules: "rest-heroes:rest-villains"}
	}
	deliver(b, "rest-heroes", revA, 10)
	if f := flowWith(t, b.events, true); f.Progress.Reached != 7 || !f.Progress.PlanUnknown {
		t.Fatalf("a non-plan event named modules: %s %+v", bar(f), f.Progress)
	}
	c := newFB(t, 180).admitted().stage(1, "execution", C(), "").delivered(1)
	deliver(c, "rest-heroes", revA, 8)
	deliveryEvent(c, time.Second, "rest-heroes", revA, StageDeploy, OuterStepVerdict, flowevent.KindFailed, "rollout-failed")
	deliveryEvent(c, time.Second, "rest-heroes", revA, StageDeploy, OuterStepPipeline, flowevent.KindStarted, "")
	c.events[len(c.events)-1].Attempt = 2
	if f := flowWith(t, c.events, true); f.Progress.StoppedAt != MilestoneDeployed {
		t.Fatalf("a pipeline start outside build cleared the stop: %s %+v", bar(f), f.Progress)
	}
}

// H1: while a stop holds, a completed verdict (a later stage's, or a late
// one of an earlier stage) never clears it; a named retry does.
func TestProgressCompletedVerdictDoesNotClearAStop(t *testing.T) {
	b := newFB(t, 181).admitted().stage(1, "execution", C(), "").delivered(1)
	deliver(b, "rest-heroes", revA, 8)
	deliveryEvent(b, time.Second, "rest-heroes", revA, StageDeploy, OuterStepVerdict, flowevent.KindFailed, "rollout-failed")
	deliveryEvent(b, time.Second, "rest-heroes", revA, StageProductionVerify, OuterStepVerdict, flowevent.KindCompleted, "")
	if f := flowWith(t, b.events, true); f.Progress.StoppedAt != MilestoneDeployed || bar(f) != "rrrrrrrrrfp" {
		t.Fatalf("a later verdict cleared the stop: %s %+v", bar(f), f.Progress)
	}
	deliveryEvent(b, time.Second, "rest-heroes", revA, StageBuild, OuterStepVerdict, flowevent.KindCompleted, "")
	if f := flowWith(t, b.events, true); f.Progress.StoppedAt != MilestoneDeployed {
		t.Fatalf("a late build verdict cleared the stop: %s %+v", bar(f), f.Progress)
	}
	deliveryEvent(b, time.Second, "rest-heroes", revA, StageDeploy, "patch", flowevent.KindRetried, "")
	deliveryEvent(b, time.Second, "rest-heroes", revA, StageDeploy, OuterStepVerdict, flowevent.KindCompleted, "")
	if f := flowWith(t, b.events, true); f.Progress.StoppedAt != "" || bar(f) != "rrrrrrrrrrc" {
		t.Fatalf("%s %+v", bar(f), f.Progress)
	}
	// A block holds the same way.
	k := newFB(t, 182).admitted().stage(1, "execution", C(), "").delivered(1)
	deliveryEvent(k, time.Second, "rest-heroes", revA, StageBuild, OuterStepVerdict, flowevent.KindQuarantined, "uncertain")
	deliveryEvent(k, time.Second, "rest-heroes", revA, StageBuild, OuterStepVerdict, flowevent.KindCompleted, "")
	if f := flowWith(t, k.events, true); milestoneOf(t, f, MilestoneBuilt).State != MilestoneBlocked {
		t.Fatalf("%s %+v", bar(f), f.Progress)
	}
}

// H2 and H3: a run without a valid module plan reaches no outer milestone
// and reads "module plan unknown"; a real failure still shows.
func TestProgressModulePlanUnknown(t *testing.T) {
	cases := map[string]func(b *fb){
		"missing": func(b *fb) {},
		"empty":   func(b *fb) { planRun(b, revA, ""); b.events[len(b.events)-1].Attributes[AttributeModuleCount] = "0" },
		"trailing colon": func(b *fb) {
			planRun(b, revA, "rest-heroes:")
		},
		"unsorted":  func(b *fb) { planRun(b, revA, "rest-villains:rest-heroes") },
		"duplicate": func(b *fb) { planRun(b, revA, "rest-heroes:rest-heroes") },
		"no count": func(b *fb) {
			planRun(b, revA, "rest-heroes")
			delete(b.events[len(b.events)-1].Attributes, AttributeModuleCount)
		},
		"count off": func(b *fb) {
			planRun(b, revA, "rest-heroes")
			b.events[len(b.events)-1].Attributes[AttributeModuleCount] = "2"
		},
		"foreign": func(b *fb) { planRun(b, revA, "rest-heroes"); b.events[len(b.events)-1].Component = "worker" },
		"wrong kind": func(b *fb) {
			planRun(b, revA, "rest-heroes")
			b.events[len(b.events)-1].Kind = flowevent.KindProgressed
		},
	}
	for name, plan := range cases {
		b := newFB(t, 183).admitted().stage(1, "execution", C(), "").delivered(1)
		plan(b)
		for _, stage := range []string{StageBuild, StageRelease, StageDeploy, StageProductionVerify} {
			rawDelivery(b, time.Second, "rest-heroes", revA, stage, OuterStepVerdict, flowevent.KindCompleted, "")
		}
		f := flowWith(t, b.events, true)
		m := milestoneOf(t, f, MilestoneBuilt)
		if bar(f) != "rrrrrrrbppp" || !f.Progress.PlanUnknown || m.Diagnostic != DiagnosticPlanUnknown || f.Progress.Reached != 7 {
			t.Errorf("%s: early success without a plan: %s %+v %+v", name, bar(f), f.Progress, m)
		}
	}
	// A real failure in a run without a plan still stops the bar.
	b := newFB(t, 184).admitted().stage(1, "execution", C(), "").delivered(1)
	rawDelivery(b, time.Second, "rest-heroes", revA, StageBuild, OuterStepVerdict, flowevent.KindCompleted, "")
	rawDelivery(b, time.Second, "rest-heroes", revA, StageRelease, OuterStepVerdict, flowevent.KindFailed, "digest-mismatch")
	if f := flowWith(t, b.events, true); f.Progress.StoppedAt != MilestoneReleased || bar(f) != "rrrrrrrpfpp" {
		t.Fatalf("%s %+v", bar(f), f.Progress)
	}
	// No outer event at all is not an unknown plan.
	c := newFB(t, 185).admitted().stage(1, "execution", C(), "").delivered(1)
	if f := flowWith(t, c.events, true); f.Progress.PlanUnknown || bar(f) != "rrrrrrrcppp" {
		t.Fatalf("%s %+v", bar(f), f.Progress)
	}
}

// A real failure of one module wins over a sibling's superseded.
func TestProgressFailureWinsOverSupersededSibling(t *testing.T) {
	b := newFB(t, 186).admitted().stage(1, "execution", C(), "").delivered(1)
	planRun(b, revA, "rest-heroes:rest-villains")
	deliver(b, "rest-heroes", revA, 7)
	deliveryEvent(b, time.Second, "rest-heroes", revA, StageRelease, OuterStepVerdict, flowevent.KindStoppedSafely, DiagnosticSuperseded)
	deliveryEvent(b, time.Second, "rest-villains", revA, StageBuild, OuterStepVerdict, flowevent.KindFailed, "build-failed")
	f := flowWith(t, b.events, true)
	if f.Progress.Superseded || f.Progress.StoppedAt != MilestoneBuilt || f.Progress.Module != "rest-villains" {
		t.Fatalf("%s %+v", bar(f), f.Progress)
	}
	if h := moduleOf(t, f, "rest-heroes"); h.Diagnostic != DiagnosticSuperseded || h.State != MilestonePending {
		t.Fatalf("%+v", f.Modules)
	}
}

// A superseded run without a module plan reads superseded, not unknown.
func TestProgressSupersededWithoutPlan(t *testing.T) {
	b := newFB(t, 187).admitted().stage(1, "execution", C(), "").delivered(1)
	rawDelivery(b, time.Second, "rest-heroes", revA, StageBuild, OuterStepVerdict, flowevent.KindStoppedSafely, DiagnosticSuperseded)
	if f := flowWith(t, b.events, true); !f.Progress.Superseded || f.Progress.PlanUnknown || bar(f) != "rrrrrrrpppp" {
		t.Fatalf("%s %+v", bar(f), f.Progress)
	}
}
