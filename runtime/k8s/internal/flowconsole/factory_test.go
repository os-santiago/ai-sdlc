package flowconsole

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

const liveFactoryFixture = "../../components/flow-console/fixtures/factory-live-2026-12-01.jsonl"

var liveFactoryNow = time.Date(2026, 12, 1, 9, 7, 24, 0, time.UTC)

func loadFactoryFixture(t *testing.T) []flowevent.Event {
	t.Helper()
	file, err := os.Open(liveFactoryFixture)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	events, err := LoadFixture(file)
	if err != nil {
		t.Fatal(err)
	}
	return events
}

func flowOf(t *testing.T, doc FactoryDocument, issue int) FactoryFlow {
	t.Helper()
	for _, f := range doc.Flows {
		if f.Issue == issue {
			return f
		}
	}
	t.Fatal("no flow for issue", issue)
	return FactoryFlow{}
}

// The live snapshot of 2026-12-01 (issues 1, 2 and 14 of the public fork):
// #14 merged; #2 was published, its external review child was refused at
// verification and the verification repair ended in a terminal rejection;
// #1 was refused at verification. The journal recorded only
// reason=comparison-failed for both refusals, so their decide reason is not
// recorded.
func TestFactoryLiveFixture(t *testing.T) {
	doc := Factory(loadFactoryFixture(t), Status{Source: "journal", Window: "24h0m0s"}, liveFactoryNow)
	if doc.Version != FactoryVersion || doc.Window.Events != 182 || doc.Window.Span != "24h0m0s" || doc.Window.From == nil {
		t.Fatalf("window %+v", doc.Window)
	}
	y := doc.Yield
	if y.Flows != 3 || y.Delivered != 1 || y.Failed != 2 || y.InProgress != 0 || y.Terminal != 3 || y.FirstPass != 1 ||
		y.RepairedTerminal != 1 || y.RepairedDelivered != 0 {
		t.Fatalf("yield %+v", y)
	}
	if *y.SuccessRate != 1.0/3 || *y.FirstPassYield != 1.0/3 || *y.RepairRecovery != 0 {
		t.Fatal("rates", *y.SuccessRate, *y.FirstPassYield, *y.RepairRecovery)
	}

	d := flowOf(t, doc, 14)
	if d.Outcome != OutcomeDelivered || d.Category != CategoryDelivered || d.Station != "merge" || d.Repaired || d.Decided.Stage != "merge" ||
		d.LeadTimeMs == nil || d.Interruptions != 2 {
		t.Fatalf("#14 %+v", d)
	}
	// Intake at 08:12:37.6 to the merge verdict at 08:45:23.
	if *d.LeadTimeMs < 32*60*1000 || *d.LeadTimeMs > 33*60*1000 {
		t.Fatal("#14 lead time", *d.LeadTimeMs)
	}

	r := flowOf(t, doc, 2)
	if r.Outcome != OutcomeFailed || r.Category != "repair-refused" || r.Station != "repair" || r.Cause != "terminal-rejection" ||
		r.Trigger == nil || *r.Trigger != (FactoryCause{Station: "verification", Cause: CauseNotRecorded}) ||
		!r.Repaired || len(r.RepairOrigins) != 1 || r.RepairOrigins[0] != "external-review" || r.Attempts != 2 ||
		r.Decided.Step != "repair" || r.Decided.Attempt != 2 {
		t.Fatalf("#2 %+v trigger %+v", r, r.Trigger)
	}
	wantPath := []string{"intake", "admission", "generation", "intake", "admission", "generation", "intake", "admission", "generation",
		"verification", "review", "publication", "external-review", "repair", "generation", "verification", "repair"}
	if len(r.Path) != len(wantPath) {
		t.Fatal("#2 path", r.Path)
	}
	for i := range wantPath {
		if r.Path[i] != wantPath[i] {
			t.Fatal("#2 path", r.Path)
		}
	}

	v := flowOf(t, doc, 1)
	if v.Outcome != OutcomeFailed || v.Category != "verification-refused" || v.Station != "verification" || v.Cause != CauseNotRecorded ||
		v.Trigger != nil || v.Repaired {
		t.Fatalf("#1 %+v", v)
	}

	if len(doc.Failures) != 2 {
		t.Fatalf("failures %+v", doc.Failures)
	}
	if doc.Lots.Count != 1 || doc.Lots.Bucket != "hour" || len(doc.Lots.Buckets) != 2 || doc.Lots.Buckets[0].Count != 1 || *doc.Lots.LeadP50Ms != *d.LeadTimeMs {
		t.Fatalf("lots %+v", doc.Lots)
	}
	if len(doc.Lots.Deliveries) != 1 || doc.Lots.Deliveries[0].ID != d.Decided.ID {
		t.Fatalf("delivery identity %+v", doc.Lots.Deliveries)
	}
	// Tool errors of #2 (both followed by more work) and its uncertain stop
	// (followed by a new admission and work): all resolved.
	if doc.Incidents.Total != 3 || doc.Incidents.Open != 0 {
		t.Fatalf("incidents %+v", doc.Incidents)
	}
	st := map[string]FactoryStation{}
	for _, s := range doc.Stations {
		st[s.Station] = s
	}
	if len(doc.Stations) != len(Stations) || st["generation"].Work != flowevent.WorkGenerative || st["review"].Work != flowevent.WorkGenerative ||
		st["verification"].Work != flowevent.WorkAutomated || st["merge"].Work != flowevent.WorkAutomated {
		t.Fatalf("station work %+v", doc.Stations)
	}
	// Generation: three candidates captured (#1, #2, #14) and the child's,
	// two stops (#2 uncertain, #14 authority-revoked).
	if g := st["generation"]; g.Completed != 4 || g.Stopped != 2 || g.Refused != 0 || g.Runs != 5 || g.Waits != 6 {
		t.Fatalf("generation %+v", g)
	}
	if v := st["verification"]; v.Completed != 2 || v.Refused != 2 || v.Runs != 4 {
		t.Fatalf("verification %+v", v)
	}
	if r := st["repair"]; r.Completed != 1 || r.Refused != 1 || r.Measured || r.ProcessingP50Ms != nil {
		t.Fatalf("repair %+v", r)
	}
	if m := st["merge"]; m.Completed != 1 || m.Waits != 1 || *m.QueueP50Ms < 9000 || *m.QueueP50Ms > 11000 {
		t.Fatalf("merge %+v", m)
	}
	// The queue p90 is #14's second work item, which waited 9 min 6 s for its
	// claim (546 s). #14's first work item waited unclaimed until the second
	// was planned (203 s; its authority was revoked later): a replaced work
	// item's wait ends when it was replaced, and is never processing time.
	if g := st["generation"]; *g.QueueP90Ms != 546477 || g.Waits != 6 || g.QueueTotalMs != 1176217 {
		t.Fatalf("generation queue %+v", g)
	}
	if doc.Bottleneck == nil || doc.Bottleneck.Station != "generation" || doc.Bottleneck.Metric != "load-share" || doc.Bottleneck.Share <= 0.5 {
		t.Fatalf("bottleneck %+v", doc.Bottleneck)
	}
}

// The decide reason, once events carry it, is the refusal's cause.
func TestFactoryVerificationDecision(t *testing.T) {
	events := loadFactoryFixture(t)
	for i, e := range events {
		if e.Stage == "verification" && e.Step == "verdict" && e.Kind == flowevent.KindFailed {
			decision := "candidate-failed"
			if e.Issue == 1 {
				decision = "no-test-change"
			}
			a := map[string]string{"decision": decision}
			for k, v := range e.Attributes {
				a[k] = v
			}
			events[i].Attributes = a
		}
	}
	doc := Factory(events, Status{}, liveFactoryNow)
	if v := flowOf(t, doc, 1); v.Category != "verification-refused" || v.Cause != "no-test-change" {
		t.Fatalf("#1 %+v", v)
	}
	if r := flowOf(t, doc, 2); r.Trigger == nil || *r.Trigger != (FactoryCause{Station: "verification", Cause: "candidate-failed"}) || r.Cause != "terminal-rejection" {
		t.Fatalf("#2 %+v", r)
	}
}

// fb builds one lane of synthetic events.
type fb struct {
	t      *testing.T
	events []flowevent.Event
	issue  int
	item   string
	at     time.Time
}

func newFB(t *testing.T, issue int) *fb {
	return &fb{t: t, issue: issue, item: "00000000-0000-4000-8000-" + strconv.FormatInt(int64(100000000000+issue), 10), at: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
}

// add appends an event dt after the previous one.
func (b *fb) add(dt time.Duration, attempt int, stage, step, kind, diagnostic string, attributes ...string) *fb {
	b.t.Helper()
	b.at = b.at.Add(dt)
	var a map[string]string
	for i := 0; i+1 < len(attributes); i += 2 {
		if a == nil {
			a = map[string]string{}
		}
		a[attributes[i]] = attributes[i+1]
	}
	e := flowevent.Event{Version: flowevent.Version, ID: flowevent.NewID("factory-test", strconv.Itoa(b.issue), strconv.Itoa(len(b.events))), Time: b.at,
		Component: flowevent.ComponentOf(stage), Repository: "example-org/service", Issue: b.issue, Attempt: attempt, Stage: stage, Step: step, Kind: kind,
		Work: flowevent.Classify(stage, step), Diagnostic: diagnostic, Attributes: a}
	if stage != "intake" && stage != "admission" {
		e.WorkItem = b.item
	} else {
		e.Attempt = 0
	}
	if err := e.Validate(); err != nil {
		b.t.Fatal(err)
	}
	b.events = append(b.events, e)
	return b
}

func (b *fb) admitted() *fb {
	return b.add(0, 0, "intake", "observed", flowevent.KindCompleted, "").
		add(time.Second, 0, "admission", "decision", flowevent.KindCompleted, "", "decision", "accepted").
		add(time.Second, 1, "planning", "work-item", flowevent.KindCompleted, "")
}

// stage runs a claimed stage to its verdict (or the execution candidate).
func (b *fb) stage(attempt int, stage, kind, diagnostic string, attributes ...string) *fb {
	step := "verdict"
	if stage == "execution" {
		step = "candidate"
		if kind != flowevent.KindCompleted {
			step = "stop"
		}
	}
	return b.add(time.Second, attempt, stage, "queued", flowevent.KindWaiting, "").
		add(10*time.Second, attempt, stage, "claim", flowevent.KindStarted, "").
		add(time.Minute, attempt, stage, step, kind, diagnostic, attributes...)
}

func (b *fb) delivered(attempt int) *fb {
	return b.stage(attempt, "verification", flowevent.KindCompleted, "").stage(attempt, "review", flowevent.KindCompleted, "").
		stage(attempt, "publication", flowevent.KindCompleted, "").stage(attempt, "merge", flowevent.KindCompleted, "")
}

func classifyOne(t *testing.T, b *fb) FactoryFlow {
	t.Helper()
	doc := Factory(b.events, Status{}, b.at.Add(time.Minute))
	if len(doc.Flows) != 1 {
		t.Fatal("flows", len(doc.Flows))
	}
	return doc.Flows[0]
}

// Every category, from synthetic events: the category, its station, its
// cause and the event that decided it.
func TestFactoryClassifiesEveryCategory(t *testing.T) {
	F, S, C := flowevent.KindFailed, flowevent.KindStoppedSafely, flowevent.KindCompleted
	cases := []struct {
		name                     string
		build                    func(b *fb)
		outcome, category, cause string
		station, state           string
		trigger                  *FactoryCause
		repaired                 bool
	}{
		{"delivered first pass", func(b *fb) { b.admitted().stage(1, "execution", C, "").delivered(1) }, OutcomeDelivered, CategoryDelivered, "", "merge", "", nil, false},
		{"in progress generating", func(b *fb) {
			b.admitted().add(time.Second, 1, "execution", "queued", flowevent.KindWaiting, "").add(time.Second, 1, "execution", "claim", flowevent.KindStarted, "")
		}, OutcomeInProgress, CategoryInProgress, "", "generation", "working", nil, false},
		{"in progress awaiting merge", func(b *fb) {
			b.admitted().stage(1, "execution", C, "").stage(1, "verification", C, "").stage(1, "review", C, "").stage(1, "publication", C, "")
		}, OutcomeInProgress, CategoryInProgress, "", "merge", "queued", nil, false},
		{"in progress lease lapsed", func(b *fb) {
			b.admitted().add(time.Second, 1, "execution", "queued", flowevent.KindWaiting, "").add(time.Second, 1, "execution", "claim", flowevent.KindStarted, "").
				add(time.Minute, 1, "execution", "lease", flowevent.KindBlocked, "lease-lapsed")
		}, OutcomeInProgress, CategoryInProgress, "", "generation", "blocked", nil, false},
		{"verification refused with decision", func(b *fb) {
			b.admitted().stage(1, "execution", C, "").stage(1, "verification", F, "comparison-failed", "reason", "comparison-failed", "decision", "regression")
		}, OutcomeFailed, "verification-refused", "regression", "verification", "", nil, false},
		{"verification refused without decision", func(b *fb) {
			b.admitted().stage(1, "execution", C, "").stage(1, "verification", F, "comparison-failed", "reason", "comparison-failed")
		}, OutcomeFailed, "verification-refused", CauseNotRecorded, "verification", "", nil, false},
		{"verification stopped", func(b *fb) {
			b.admitted().stage(1, "execution", C, "").stage(1, "verification", S, "expired", "reason", "expired")
		}, OutcomeFailed, "verification-stopped", "expired", "verification", "", nil, false},
		{"review requested changes", func(b *fb) {
			b.admitted().stage(1, "execution", C, "").stage(1, "verification", C, "").stage(1, "review", F, "request-changes", "reason", "request-changes")
		}, OutcomeFailed, "review-refused", "request-changes", "review", "", nil, false},
		{"repair exhausted", func(b *fb) {
			b.admitted().stage(1, "execution", C, "").stage(1, "verification", F, "comparison-failed", "decision", "candidate-failed").
				add(time.Minute, 1, "verification", "repair", S, "exhausted", "repair", "verification", "status", "exhausted")
		}, OutcomeFailed, "repair-stopped", "exhausted", "repair", "", &FactoryCause{"verification", "candidate-failed"}, false},
		{"repair terminal rejection", func(b *fb) {
			b.admitted().stage(1, "execution", C, "").stage(1, "verification", F, "comparison-failed", "decision", "candidate-failed").
				add(time.Minute, 1, "verification", "repair", flowevent.KindProgressed, "", "repair", "verification", "status", "forwarded").
				add(time.Second, 2, "execution", "attempt", flowevent.KindRetried, "", "previousAttempt", "1", "repair", "verification").
				stage(2, "execution", C, "").stage(2, "verification", F, "comparison-failed", "decision", "test-deleted").
				add(time.Minute, 2, "verification", "repair", F, "terminal-rejection", "repair", "verification", "status", "terminal-rejection")
		}, OutcomeFailed, "repair-refused", "terminal-rejection", "repair", "", &FactoryCause{"verification", "test-deleted"}, true},
		{"repair not authorized", func(b *fb) {
			b.admitted().stage(1, "execution", C, "").stage(1, "verification", F, "comparison-failed").
				add(time.Minute, 1, "verification", "repair", S, "not-authorized", "status", "not-authorized")
		}, OutcomeFailed, "repair-stopped", "not-authorized", "repair", "", &FactoryCause{"verification", CauseNotRecorded}, false},
		{"repaired and delivered", func(b *fb) {
			b.admitted().stage(1, "execution", C, "").stage(1, "verification", F, "comparison-failed", "decision", "candidate-failed").
				add(time.Minute, 1, "verification", "repair", flowevent.KindProgressed, "", "status", "forwarded").
				add(time.Second, 2, "execution", "attempt", flowevent.KindRetried, "", "previousAttempt", "1", "repair", "verification").
				stage(2, "execution", C, "").delivered(2)
		}, OutcomeDelivered, CategoryDelivered, "", "merge", "", nil, true},
		{"external review expired", func(b *fb) {
			b.admitted().stage(1, "execution", C, "").stage(1, "verification", C, "").stage(1, "review", C, "").stage(1, "publication", C, "").
				add(time.Minute, 1, "external-review", "round", flowevent.KindStarted, "", "round", "1").
				add(time.Hour, 1, "external-review", "round", S, "expired", "round", "1", "status", "expired")
		}, OutcomeFailed, "external-review-stopped", "expired", "external-review", "", nil, false},
		{"admission rejected", func(b *fb) {
			b.add(0, 0, "intake", "observed", C, "").add(time.Second, 0, "admission", "decision", F, "rejected", "decision", "rejected", "risk", "critical")
		}, OutcomeFailed, "admission-refused", "rejected", "admission", "", nil, false},
		{"admission needs a person", func(b *fb) {
			b.add(0, 0, "intake", "observed", C, "").add(time.Second, 0, "admission", "decision", flowevent.KindBlocked, "needs-human", "decision", "needs-human")
		}, OutcomeInProgress, CategoryInProgress, "", "admission", "blocked", nil, false},
		{"admission awaits the author", func(b *fb) {
			b.add(0, 0, "intake", "observed", C, "").add(time.Second, 0, "admission", "decision", flowevent.KindBlocked, "needs-clarification", "decision", "needs-clarification")
		}, OutcomeFailed, "admission-refused", "needs-clarification", "admission", "", nil, false},
		{"execution stopped", func(b *fb) {
			b.admitted().stage(1, "execution", S, "worker-exit-22", "reason", "uncertain", "exitCode", "22")
		}, OutcomeFailed, "generation-stopped", "worker-exit-22", "generation", "", nil, false},
		{"publication refused", func(b *fb) {
			b.admitted().stage(1, "execution", C, "").stage(1, "verification", C, "").stage(1, "review", C, "").stage(1, "publication", F, "rejected", "reason", "rejected")
		}, OutcomeFailed, "publication-refused", "rejected", "publication", "", nil, false},
		{"merge stopped", func(b *fb) {
			b.admitted().stage(1, "execution", C, "").stage(1, "verification", C, "").stage(1, "review", C, "").stage(1, "publication", C, "").
				stage(1, "merge", S, "revoked", "reason", "revoked")
		}, OutcomeFailed, "merge-stopped", "revoked", "merge", "", nil, false},
		{"stranded pull request superseded", func(b *fb) {
			b.admitted().stage(1, "execution", C, "").stage(1, "verification", C, "").stage(1, "review", C, "").stage(1, "publication", C, "").
				add(time.Minute, 1, "merge", "stranded", flowevent.KindBlocked, DiagnosticMergeStranded, "reason", "review-configuration").
				add(time.Hour, 1, "merge", "superseded", S, DiagnosticMergeSuperseded, "reason", "review-configuration")
		}, OutcomeFailed, "merge-stopped", DiagnosticMergeSuperseded, "merge", "", nil, false},
		{"stranded supersession uncertain", func(b *fb) {
			b.admitted().stage(1, "execution", C, "").stage(1, "verification", C, "").stage(1, "review", C, "").stage(1, "publication", C, "").
				add(time.Minute, 1, "merge", "stranded", flowevent.KindBlocked, DiagnosticMergeStranded, "reason", "recipe").
				add(time.Hour, 1, "merge", "superseded", S, DiagnosticMergeSupersessionUncertain, "reason", "recipe")
		}, OutcomeFailed, "merge-stopped", DiagnosticMergeSupersessionUncertain, "merge", "", nil, false},
		{"quarantined publication", func(b *fb) {
			b.admitted().stage(1, "execution", C, "").stage(1, "verification", C, "").stage(1, "review", C, "").stage(1, "publication", S, "uncertain", "reason", "uncertain").
				add(0, 1, "publication", "pull-request", flowevent.KindQuarantined, "unresolved-effect", "reason", "uncertain")
		}, OutcomeFailed, CategoryQuarantined, "unresolved-effect", "publication", "", &FactoryCause{"publication", "uncertain"}, false},
		{"quarantine reconciled", func(b *fb) {
			b.admitted().stage(1, "execution", C, "").stage(1, "verification", C, "").stage(1, "review", C, "").stage(1, "publication", S, "uncertain", "reason", "uncertain").
				add(0, 1, "publication", "pull-request", flowevent.KindQuarantined, "unresolved-effect").
				add(5*time.Minute, 1, "publication", "reconciled", flowevent.KindProgressed, "not-sent", "effect", "pull-request")
		}, OutcomeFailed, "publication-stopped", "uncertain", "publication", "", nil, false},
		{"cleanup uncertain after refusal", func(b *fb) {
			b.admitted().stage(1, "execution", C, "").stage(1, "verification", F, "comparison-failed", "decision", "harness-changed").
				add(0, 1, "verification", "cleanup", flowevent.KindQuarantined, "cleanup-uncertain", "cleanup", "uncertain")
		}, OutcomeFailed, CategoryQuarantined, "cleanup-uncertain", "verification", "", &FactoryCause{"verification", "harness-changed"}, false},
		{"unclassified stop", func(b *fb) {
			b.admitted().stage(1, "execution", C, "").add(time.Minute, 1, "verification", "tests", F, "")
		}, OutcomeFailed, CategoryUnclassified, CauseUnknown, "verification", "", nil, false},
		{"stop without a reason", func(b *fb) {
			b.admitted().stage(1, "execution", S, "")
		}, OutcomeFailed, "generation-stopped", CauseUnknown, "generation", "", nil, false},
		{"stopped then restarted is in progress", func(b *fb) {
			b.admitted().stage(1, "execution", S, "uncertain", "reason", "uncertain").
				add(time.Minute, 2, "execution", "attempt", flowevent.KindRetried, "", "previousAttempt", "1").
				add(time.Second, 2, "execution", "queued", flowevent.KindWaiting, "")
		}, OutcomeInProgress, CategoryInProgress, "", "generation", "queued", nil, false},
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b := newFB(t, 100+i)
			c.build(b)
			f := classifyOne(t, b)
			if f.Outcome != c.outcome || f.Category != c.category || f.Cause != c.cause || f.Station != c.station || f.State != c.state || f.Repaired != c.repaired {
				t.Fatalf("got %s %s cause=%q station=%s state=%q repaired=%v, path %v", f.Outcome, f.Category, f.Cause, f.Station, f.State, f.Repaired, f.Path)
			}
			if (f.Trigger == nil) != (c.trigger == nil) || (c.trigger != nil && *f.Trigger != *c.trigger) {
				t.Fatalf("trigger %+v, want %+v", f.Trigger, c.trigger)
			}
			if f.Decided.ID == "" {
				t.Fatal("no deciding event")
			}
		})
	}
}

// A stop of one work item while another work item of the same flow runs
// does not end the flow, and an admission refusal while work runs does not
// either.
func TestFactoryStopWhileAnotherWorkItemRuns(t *testing.T) {
	b := newFB(t, 7).admitted()
	b.add(time.Second, 1, "execution", "queued", flowevent.KindWaiting, "")
	first := b.item
	b.item = "00000000-0000-4000-8000-000000000777"
	b.add(time.Second, 0, "admission", "decision", flowevent.KindFailed, "rejected", "decision", "rejected").
		add(time.Second, 0, "admission", "decision", flowevent.KindCompleted, "", "decision", "accepted").
		add(time.Second, 1, "execution", "queued", flowevent.KindWaiting, "")
	b.item = first
	b.add(time.Minute, 1, "execution", "stop", flowevent.KindStoppedSafely, "authority-revoked")
	f := classifyOne(t, b)
	if f.Outcome != OutcomeInProgress || f.Station != "generation" || f.State != "queued" || f.Interruptions != 2 {
		t.Fatalf("%+v", f)
	}
}

// Labels after the work ended neither decide nor resume a flow.
func TestFactoryLabelsDoNotDecide(t *testing.T) {
	b := newFB(t, 8).admitted().stage(1, "execution", C(), "").delivered(1).
		add(time.Minute, 0, "intake", "observed", flowevent.KindCompleted, "", "generation", "2").
		add(time.Second, 0, "admission", "issue-closed", flowevent.KindCompleted, "", "decision", "rejected").
		add(time.Second, 0, "admission", "after-issue-closed", flowevent.KindFailed, "rejected", "decision", "rejected")
	if f := classifyOne(t, b); f.Outcome != OutcomeDelivered {
		t.Fatalf("%+v", f)
	}
	r := newFB(t, 9).admitted().stage(1, "execution", C(), "").stage(1, "verification", flowevent.KindFailed, "comparison-failed").
		add(time.Minute, 0, "admission", "after-work-stopped", flowevent.KindFailed, "rejected", "decision", "rejected")
	if f := classifyOne(t, r); f.Category != "verification-refused" {
		t.Fatalf("%+v", f)
	}
}

// A reopened issue delivered twice is two lots with their own lead times.
func TestFactoryReopenedIssueLots(t *testing.T) {
	b := newFB(t, 10).admitted().stage(1, "execution", C(), "").delivered(1)
	firstMerge := b.at
	b.item = "00000000-0000-4000-8000-000000001010" // a reopened issue gets a new work item
	b.add(2*time.Hour, 0, "intake", "observed", flowevent.KindCompleted, "")
	reopened := b.at.Add(time.Second)
	b.add(time.Second, 0, "admission", "decision", flowevent.KindCompleted, "", "decision", "accepted").
		add(time.Second, 1, "planning", "work-item", flowevent.KindCompleted, "")
	open := Factory(b.events, Status{}, b.at)
	if open.Flows[0].Outcome != OutcomeInProgress {
		t.Fatalf("reopened flow %+v", open.Flows[0])
	}
	b.stage(1, "execution", C(), "").delivered(1)
	doc := Factory(b.events, Status{}, b.at)
	if doc.Flows[0].Outcome != OutcomeDelivered || doc.Lots.Count != 2 {
		t.Fatalf("%+v", doc.Lots)
	}
	leads := map[int64]bool{}
	for _, d := range doc.Lots.Deliveries {
		leads[d.LeadTimeMs] = true
	}
	if !leads[ms(firstMerge.Sub(b.events[0].Time))] || !leads[ms(b.at.Sub(reopened))] {
		t.Fatalf("lead times %+v", doc.Lots.Deliveries)
	}
}

func C() string { return flowevent.KindCompleted }

// Processing time never holds queue or blocked time: an execution claimed
// after a 10 s wait, whose lease lapsed 1 min after the claim and that
// stopped an hour later, processed for 1 min and waited 10 s.
func TestFactoryProcessingExcludesWaitsAndBlocks(t *testing.T) {
	b := newFB(t, 11).admitted().
		add(time.Second, 1, "execution", "queued", flowevent.KindWaiting, "").
		add(10*time.Second, 1, "execution", "claim", flowevent.KindStarted, "").
		add(time.Minute, 1, "execution", "lease", flowevent.KindBlocked, "lease-lapsed").
		add(time.Hour, 1, "execution", "stop", flowevent.KindStoppedSafely, "expired")
	doc := Factory(b.events, Status{}, b.at)
	g := doc.Stations[2]
	if g.Station != "generation" || g.Runs != 1 || *g.ProcessingP50Ms != 60000 || g.ProcessingTotalMs != 60000 || *g.QueueP50Ms != 10000 {
		t.Fatalf("%+v", g)
	}
	// The waitedMs attribute wins over the queued and claim events.
	w := newFB(t, 12).admitted().
		add(time.Second, 1, "verification", "queued", flowevent.KindWaiting, "", "waitedMs", "4000").
		add(10*time.Second, 1, "verification", "claim", flowevent.KindStarted, "")
	doc = Factory(w.events, Status{}, w.at)
	if v := doc.Stations[3]; v.Waits != 1 || *v.QueueP50Ms != 4000 {
		t.Fatalf("%+v", v)
	}
}

// Bottleneck: the largest share of queue plus processing time; without any
// time, the largest WIP.
func TestFactoryBottleneck(t *testing.T) {
	list := []FactoryStation{{Station: "generation", QueueTotalMs: 1000, ProcessingTotalMs: 5000, WIP: 1},
		{Station: "merge", QueueTotalMs: 7000, ProcessingTotalMs: 0, WIP: 3}, {Station: "review", ProcessingTotalMs: 1000}}
	b := bottleneck(list)
	if b == nil || b.Station != "merge" || b.Metric != "load-share" || b.LoadMs != 7000 || b.Share != 0.5 || b.WIP != 3 {
		t.Fatalf("%+v", b)
	}
	b = bottleneck([]FactoryStation{{Station: "intake"}, {Station: "admission", WIP: 2}, {Station: "merge", WIP: 1}})
	if b == nil || b.Station != "admission" || b.Metric != "wip" {
		t.Fatalf("%+v", b)
	}
	if bottleneck([]FactoryStation{{Station: "intake"}}) != nil {
		t.Fatal("bottleneck without data")
	}
	// Ties keep the earlier station in flow order.
	if b := bottleneck([]FactoryStation{{Station: "generation", ProcessingTotalMs: 5}, {Station: "merge", ProcessingTotalMs: 5}}); b.Station != "generation" {
		t.Fatalf("%+v", b)
	}
}

// Lots: hourly buckets up to 48 h, daily beyond, bounded.
func TestFactoryLotBuckets(t *testing.T) {
	from := time.Date(2026, 12, 1, 8, 30, 0, 0, time.UTC)
	d := []FactoryDelivery{{Lane: "a", Time: from.Add(10 * time.Minute), LeadTimeMs: 100}, {Lane: "b", Time: from.Add(2 * time.Hour), LeadTimeMs: 300}}
	l := lots(d, []int64{100, 300}, FactoryWindow{From: &from, Now: from.Add(3 * time.Hour)})
	if l.Bucket != "hour" || len(l.Buckets) != 4 || l.Buckets[0].Count != 1 || l.Buckets[2].Count != 1 || l.Count != 2 || *l.LeadP50Ms != 100 || *l.LeadP90Ms != 300 {
		t.Fatalf("%+v", l)
	}
	if l.Deliveries[0].Lane != "b" {
		t.Fatal("deliveries not newest first")
	}
	l = lots(d, nil, FactoryWindow{From: &from, Now: from.Add(72 * time.Hour)})
	if l.Bucket != "day" || len(l.Buckets) != 4 || l.Buckets[0].Count != 2 || l.LeadP50Ms != nil {
		t.Fatalf("%+v", l)
	}
	l = lots(nil, nil, FactoryWindow{From: &from, Now: from.Add(1000 * 24 * time.Hour)})
	if len(l.Buckets) != maxFactoryBuckets {
		t.Fatal("buckets", len(l.Buckets))
	}
	if p := percentile([]int64{5, 1, 4, 2, 3}, 0.5); *p != 3 {
		t.Fatal("p50", *p)
	}
	if p := percentile([]int64{5, 1, 4, 2, 3, 6, 7, 8, 9, 10}, 0.9); *p != 9 {
		t.Fatal("p90", *p)
	}
}

// Incidents: each andon signal once, resolved by later moving work of the
// same flow, open otherwise; normal degradations are not incidents.
func TestFactoryIncidents(t *testing.T) {
	b := newFB(t, 13).admitted().
		add(time.Second, 1, "execution", "queued", flowevent.KindWaiting, "").
		add(11*time.Minute, 1, "execution", "queued", flowevent.KindWaiting, "stale-wait").
		add(time.Second, 1, "execution", "claim", flowevent.KindStarted, "").
		add(time.Second, 1, "execution", "model-call", flowevent.KindDegraded, "model-status-503").
		add(time.Second, 1, "execution", "model-call", flowevent.KindDegraded, "model-status-429").
		add(time.Second, 1, "execution", "cleanup", flowevent.KindDegraded, "cleanup-retried").
		add(time.Second, 1, "execution", "model-call", flowevent.KindProgressed, "").
		add(time.Second, 1, "execution", "tool-call", flowevent.KindDegraded, "tool-error").
		add(time.Second, 1, "execution", "stop", flowevent.KindStoppedSafely, "uncertain")
	doc := Factory(b.events, Status{}, b.at)
	if doc.Incidents.Total != 4 || doc.Incidents.Open != 2 {
		t.Fatalf("%+v", doc.Incidents)
	}
	open := map[string]bool{}
	for _, i := range doc.Incidents.Items {
		if !i.Resolved {
			open[i.Diagnostic] = true
		} else if i.ResolvedAt == nil {
			t.Fatal("resolved without a time")
		}
		if i.Station != "generation" {
			t.Fatal("station", i.Station)
		}
	}
	if !open["tool-error"] || !open["uncertain"] || doc.Incidents.Items[0].Resolved {
		t.Fatalf("%+v", doc.Incidents.Items)
	}
}

// The document is deterministic and bounded.
func TestFactoryDeterministicAndBounded(t *testing.T) {
	end := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	events := Synthetic(1200, end)
	a, b := Factory(events, Status{}, end), Factory(events, Status{}, end)
	if len(a.Flows) != MaxFactoryFlows || a.Yield.Flows != 1200 || len(a.Incidents.Items) > MaxFactoryIncidents {
		t.Fatal("bounds", len(a.Flows), a.Yield.Flows, len(a.Incidents.Items))
	}
	for i := range a.Flows {
		if a.Flows[i].Lane != b.Flows[i].Lane || a.Flows[i].Category != b.Flows[i].Category {
			t.Fatal("not deterministic")
		}
	}
	if a.Yield.Delivered+a.Yield.Failed+a.Yield.InProgress != a.Yield.Flows {
		t.Fatal("outcomes do not partition the flows")
	}
	sum := 0
	for _, f := range a.Failures {
		sum += f.Count
	}
	if sum != a.Yield.Failed {
		t.Fatal("failure groups do not sum to the failed flows")
	}
	empty := Factory(nil, Status{}, end)
	if empty.Yield.SuccessRate != nil || empty.Bottleneck != nil || empty.Window.From != nil || empty.Flows == nil || empty.Lots.Buckets == nil {
		t.Fatalf("empty %+v", empty)
	}
}

// /api/factory serves the document over the hub's retained events, read at
// the source's last observation, on the read-only surface.
func TestFactoryDocumentIsServed(t *testing.T) {
	hub := NewHub(1000, "journal")
	hub.Publish(loadFactoryFixture(t))
	hub.SetStatus(Status{Source: "journal", Healthy: true, ObservedAt: liveFactoryNow, Window: "24h0m0s"})
	server := httptest.NewServer((&Server{Hub: hub}).Handler())
	defer server.Close()
	resp, err := http.Get(server.URL + "/api/factory")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Content-Type"), "application/json") ||
		!strings.Contains(resp.Header.Get("Content-Security-Policy"), "default-src 'none'") || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatal("headers", resp.StatusCode, resp.Header)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var served FactoryDocument
	if err := json.Unmarshal(raw, &served); err != nil || served.Version != FactoryVersion || !served.Window.Now.Equal(liveFactoryNow) ||
		served.Yield.Delivered != 1 || served.Yield.Failed != 2 || served.Window.Source != "journal" {
		t.Fatalf("served %+v %v", served, err)
	}
	// Only bounded vocabulary, counts, durations, times and the lane ids the
	// events already expose: no free text field exists to carry anything else.
	for _, forbidden := range []string{"payload", "prompt", "body", "token", "digest", "comment"} {
		if strings.Contains(strings.ToLower(string(raw)), forbidden) {
			t.Fatal("factory document mentions", forbidden)
		}
	}
	req, _ := http.NewRequest(http.MethodPost, server.URL+"/api/factory", nil)
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatal("POST accepted")
	} else {
		resp.Body.Close()
	}
}

// Yield: a repaired delivery is not first-pass but counts as a recovery.
func TestFactoryYieldSeparatesRepairedDeliveries(t *testing.T) {
	b := newFB(t, 20).admitted().stage(1, "execution", C(), "").stage(1, "verification", flowevent.KindFailed, "comparison-failed", "decision", "candidate-failed").
		add(time.Minute, 1, "verification", "repair", flowevent.KindProgressed, "", "status", "forwarded").
		add(time.Second, 2, "execution", "attempt", flowevent.KindRetried, "", "previousAttempt", "1", "repair", "verification").
		stage(2, "execution", C(), "").delivered(2)
	plain := newFB(t, 21).admitted().stage(1, "execution", C(), "").delivered(1)
	doc := Factory(append(b.events, plain.events...), Status{}, b.at)
	y := doc.Yield
	if y.Delivered != 2 || y.FirstPass != 1 || y.RepairedTerminal != 1 || y.RepairedDelivered != 1 || *y.FirstPassYield != 0.5 || *y.RepairRecovery != 1 {
		t.Fatalf("%+v", y)
	}
}

// A missing-tests verification repair (#975) follows the same path as a
// candidate-failed one: the refusal at verification, the forwarded decision
// at repair, then the child's generation. A refusal of the repaired
// candidate ends the flow in terminal-rejection, triggered by that latest
// refusal (the child's decide reason), not by the one that started the
// repair.
func TestFactoryMissingTestsRepairPath(t *testing.T) {
	for _, reason := range []string{"no-test-change", "no-failing-test"} {
		b := newFB(t, 22).admitted().stage(1, "execution", C(), "").stage(1, "verification", flowevent.KindFailed, "comparison-failed", "decision", reason).
			add(time.Minute, 1, "verification", "repair", flowevent.KindProgressed, "", "status", "forwarded").
			add(time.Second, 2, "execution", "attempt", flowevent.KindRetried, "", "previousAttempt", "1", "repair", "verification").
			stage(2, "execution", C(), "")
		f := classifyOne(t, b)
		if !f.Repaired || !slices.Equal(f.RepairOrigins, []string{"verification"}) {
			t.Fatalf("%s repaired: %+v", reason, f)
		}
		at := slices.Index(f.Path, "verification")
		if at < 0 || at+2 >= len(f.Path) || f.Path[at+1] != "repair" || f.Path[at+2] != "generation" {
			t.Fatalf("%s path: %v", reason, f.Path)
		}
		b.stage(2, "verification", flowevent.KindFailed, "comparison-failed", "decision", "regression").
			add(time.Minute, 2, "verification", "repair", flowevent.KindFailed, "terminal-rejection", "status", "terminal-rejection")
		f = classifyOne(t, b)
		if f.Trigger == nil || *f.Trigger != (FactoryCause{Station: "verification", Cause: "regression"}) || f.Cause != "terminal-rejection" {
			t.Fatalf("%s terminal: %+v", reason, f)
		}
	}
}

// A queue left open in a flow that ended has no recorded end: it is neither
// waiting nor queue time.
func TestFactoryOpenWaitOfAnEndedFlowIsNotCounted(t *testing.T) {
	b := newFB(t, 22).admitted().stage(1, "execution", C(), "").stage(1, "verification", C(), "").
		add(time.Second, 1, "review", "queued", flowevent.KindWaiting, "").
		add(time.Second, 1, "verification", "cleanup", flowevent.KindQuarantined, "cleanup-uncertain")
	doc := Factory(b.events, Status{}, b.at.Add(time.Hour))
	if f := doc.Flows[0]; f.Category != CategoryQuarantined {
		t.Fatalf("%+v", f)
	}
	if r := doc.Stations[4]; r.Station != "review" || r.Waiting != 0 || r.QueueTotalMs != 0 {
		t.Fatalf("%+v", r)
	}
	// The same open wait in a flow in progress is waiting, with its age.
	c := newFB(t, 23).admitted().stage(1, "execution", C(), "").stage(1, "verification", C(), "").
		add(time.Second, 1, "review", "queued", flowevent.KindWaiting, "")
	doc = Factory(c.events, Status{}, c.at.Add(5*time.Minute))
	if r := doc.Stations[4]; r.Waiting != 1 || r.StaleWaiting != 0 || r.QueueTotalMs != 300000 || r.Waits != 0 || doc.Yield.InProgress != 1 {
		t.Fatalf("%+v", r)
	}
	// Past the stale-wait threshold its whole age still counts, and it is
	// flagged stale: the console's threshold, or the collector's own when
	// its stale-wait marker is there.
	doc = Factory(c.events, Status{}, c.at.Add(time.Hour))
	if r := doc.Stations[4]; r.Waiting != 1 || r.StaleWaiting != 1 || r.QueueTotalMs != 3600000 {
		t.Fatalf("%+v", r)
	}
	if r := FactoryWith(c.events, Status{}, c.at.Add(time.Hour), 2*time.Hour).Stations[4]; r.StaleWaiting != 0 || r.QueueTotalMs != 3600000 {
		t.Fatalf("configured threshold %+v", r)
	}
	queuedAt := c.at
	c.add(30*time.Minute, 1, "review", "queued", flowevent.KindWaiting, "stale-wait")
	if r := FactoryWith(c.events, Status{}, queuedAt.Add(45*time.Minute), 2*time.Hour).Stations[4]; r.StaleWaiting != 1 || r.QueueTotalMs != (45*time.Minute).Milliseconds() {
		t.Fatalf("marker threshold %+v", r)
	}
}

// A stale-wait marker repeats an open wait: it never starts or resumes work.
func TestFactoryStaleWaitMarkerIsNotAStart(t *testing.T) {
	stale := flowevent.Event{Stage: "execution", Step: "queued", Kind: flowevent.KindWaiting, Diagnostic: "stale-wait"}
	queued := flowevent.Event{Stage: "execution", Step: "queued", Kind: flowevent.KindWaiting}
	if start(stale) || !start(queued) || !andon(stale) || andon(queued) {
		t.Fatal("stale-wait classification")
	}
	if p := percentile([]int64{3, 1, 2}, 1); *p != 3 {
		t.Fatal("p100", *p)
	}
	if p := percentile([]int64{3, 1, 2}, 0); *p != 1 {
		t.Fatal("p0", *p)
	}
}

// A reopened issue whose new revision admission refuses is no longer
// delivered: the refusal decides it. The closure labels right after the
// merge do not.
func TestFactoryReopenedIssueRefusedAtAdmission(t *testing.T) {
	b := newFB(t, 24).admitted().stage(1, "execution", C(), "").delivered(1).
		add(time.Second, 0, "admission", "issue-closed", flowevent.KindCompleted, "", "decision", "rejected").
		add(time.Hour, 0, "intake", "observed", flowevent.KindCompleted, "", "generation", "3").
		add(time.Second, 0, "admission", "decision", flowevent.KindFailed, "rejected", "decision", "rejected", "risk", "critical")
	f := classifyOne(t, b)
	if f.Outcome != OutcomeFailed || f.Category != "admission-refused" || f.Cause != "rejected" {
		t.Fatalf("%+v", f)
	}
	if doc := Factory(b.events, Status{}, b.at); doc.Lots.Count != 1 {
		t.Fatal("the earlier delivery is still a lot", doc.Lots.Count)
	}
}

// An older work item whose stop never arrives does not keep the flow
// running once a newer work item replaced it: the newer one's refusal ends
// the flow, and the older one's open wait is neither waiting nor queue time.
func TestFactoryReplacedWorkItemDoesNotKeepTheFlowRunning(t *testing.T) {
	b := newFB(t, 30).admitted().add(time.Second, 1, "execution", "queued", flowevent.KindWaiting, "")
	b.item = "00000000-0000-4000-8000-000000003030"
	b.add(time.Minute, 0, "intake", "observed", flowevent.KindCompleted, "", "generation", "2").
		add(time.Second, 0, "admission", "decision", flowevent.KindCompleted, "", "decision", "accepted").
		add(time.Second, 1, "planning", "work-item", flowevent.KindCompleted, "").
		stage(1, "execution", C(), "").stage(1, "verification", flowevent.KindFailed, "comparison-failed", "decision", "regression")
	doc := Factory(b.events, Status{}, b.at.Add(10*time.Hour))
	f := doc.Flows[0]
	if f.Outcome != OutcomeFailed || f.Category != "verification-refused" || f.Cause != "regression" {
		t.Fatalf("%+v", f)
	}
	// The older work item's wait ends when the newer one is planned (62 s).
	if g := doc.Stations[2]; g.Waiting != 0 || g.QueueTotalMs != 72000 || g.Waits != 2 {
		t.Fatalf("%+v", g)
	}
	// Its late stop or quarantine is an interruption, never the outcome.
	late := newFB(t, 31).admitted().add(time.Second, 1, "execution", "queued", flowevent.KindWaiting, "")
	older := late.item
	late.item = "00000000-0000-4000-8000-000000003131"
	late.add(time.Minute, 0, "intake", "observed", flowevent.KindCompleted, "", "generation", "2").
		add(time.Second, 0, "admission", "decision", flowevent.KindCompleted, "", "decision", "accepted").
		add(time.Second, 1, "planning", "work-item", flowevent.KindCompleted, "").
		add(time.Second, 1, "execution", "queued", flowevent.KindWaiting, "")
	late.item = older
	late.add(time.Minute, 1, "execution", "stop", flowevent.KindStoppedSafely, "authority-revoked").
		add(time.Second, 1, "execution", "cleanup", flowevent.KindQuarantined, "cleanup-uncertain")
	if f := classifyOne(t, late); f.Outcome != OutcomeInProgress || f.Station != "generation" || f.State != "queued" || f.Interruptions != 1 {
		t.Fatalf("%+v", f)
	}
}

// Every denominator: in-progress flows (working, blocked, repaired) are in no
// rate's denominator, and blocked flows are counted.
func TestFactoryRateDenominators(t *testing.T) {
	var events []flowevent.Event
	add := func(b *fb) { events = append(events, b.events...) }
	add(newFB(t, 40).admitted().stage(1, "execution", C(), "").delivered(1))
	add(newFB(t, 41).admitted().stage(1, "execution", C(), "").stage(1, "verification", flowevent.KindFailed, "comparison-failed", "decision", "candidate-failed").
		add(time.Minute, 1, "verification", "repair", flowevent.KindProgressed, "", "status", "forwarded").
		add(time.Second, 2, "execution", "attempt", flowevent.KindRetried, "", "previousAttempt", "1", "repair", "verification").
		stage(2, "execution", C(), "").delivered(2))
	add(newFB(t, 42).admitted().stage(1, "execution", flowevent.KindStoppedSafely, "expired"))
	add(newFB(t, 43).admitted().add(time.Second, 1, "execution", "queued", flowevent.KindWaiting, "").add(time.Second, 1, "execution", "claim", flowevent.KindStarted, ""))
	// Working, but the issue now needs a person: blocked.
	add(newFB(t, 44).admitted().add(time.Second, 1, "execution", "queued", flowevent.KindWaiting, "").add(time.Second, 1, "execution", "claim", flowevent.KindStarted, "").
		add(time.Second, 0, "admission", "decision", flowevent.KindBlocked, "needs-clarification", "decision", "needs-clarification"))
	// Repaired and still in progress: not in the recovery denominator.
	add(newFB(t, 45).admitted().stage(1, "execution", C(), "").stage(1, "verification", flowevent.KindFailed, "comparison-failed", "decision", "candidate-failed").
		add(time.Minute, 1, "verification", "repair", flowevent.KindProgressed, "", "status", "forwarded").
		add(time.Second, 2, "execution", "attempt", flowevent.KindRetried, "", "previousAttempt", "1", "repair", "verification").
		add(time.Second, 2, "execution", "queued", flowevent.KindWaiting, ""))
	doc := Factory(events, Status{}, time.Date(2026, 12, 1, 6, 0, 0, 0, time.UTC))
	y := doc.Yield
	if y.Flows != 6 || y.Delivered != 2 || y.Failed != 1 || y.InProgress != 3 || y.Blocked != 1 || y.Terminal != 3 ||
		y.FirstPass != 1 || y.RepairedTerminal != 1 || y.RepairedDelivered != 1 {
		t.Fatalf("%+v", y)
	}
	if *y.SuccessRate != 2.0/3 || *y.FirstPassYield != 1.0/3 || *y.RepairRecovery != 1 {
		t.Fatal("rates", *y.SuccessRate, *y.FirstPassYield, *y.RepairRecovery)
	}
	for _, f := range doc.Flows {
		if f.Issue == 44 && (f.State != "blocked" || f.Station != "generation") {
			t.Fatalf("%+v", f)
		}
	}
}

// A delivery resolves an incident recorded at its own instant; processing
// restarts at a new claim of the same run, without the earlier block.
func TestFactoryDeliveryResolvesIncidentsAndReclaimsRestartProcessing(t *testing.T) {
	b := newFB(t, 50).admitted().stage(1, "execution", C(), "").stage(1, "verification", C(), "").stage(1, "review", C(), "").
		stage(1, "publication", C(), "").stage(1, "merge", C(), "").
		add(0, 1, "merge", "cleanup", flowevent.KindQuarantined, "cleanup-uncertain")
	doc := Factory(b.events, Status{}, b.at)
	if doc.Flows[0].Outcome != OutcomeDelivered || doc.Incidents.Total != 1 || doc.Incidents.Open != 0 || !doc.Incidents.Items[0].ResolvedAt.Equal(b.at) {
		t.Fatalf("%+v %+v", doc.Flows[0], doc.Incidents)
	}
	r := newFB(t, 51).admitted().
		add(time.Second, 1, "execution", "queued", flowevent.KindWaiting, "").
		add(time.Second, 1, "execution", "claim", flowevent.KindStarted, "").
		add(time.Minute, 1, "execution", "lease", flowevent.KindBlocked, "lease-lapsed").
		add(time.Hour, 1, "execution", "claim", flowevent.KindStarted, "").
		add(2*time.Minute, 1, "execution", "candidate", C(), "")
	doc = Factory(r.events, Status{}, r.at)
	if g := doc.Stations[2]; g.Runs != 1 || g.ProcessingTotalMs != 120000 {
		t.Fatalf("%+v", g)
	}
}

// Lead time never starts at the zero time: the same work item merged twice
// without work in between, and a work item that started before the previous
// delivery of the flow, each start at their own work item.
func TestFactoryLeadTimeOfRepeatedAndOverlappingDeliveries(t *testing.T) {
	b := newFB(t, 60).admitted().stage(1, "execution", C(), "").delivered(1).
		add(time.Second, 1, "merge", "verdict", C(), "")
	doc := Factory(b.events, Status{}, b.at)
	for _, d := range doc.Lots.Deliveries {
		if d.LeadTimeMs < 0 || d.LeadTimeMs > (time.Hour).Milliseconds() {
			t.Fatalf("%+v", doc.Lots.Deliveries)
		}
	}
	if doc.Lots.Count != 2 || doc.Lots.Deliveries[0].LeadTimeMs != 0 {
		t.Fatalf("%+v", doc.Lots.Deliveries)
	}
	o := newFB(t, 61).admitted().stage(1, "execution", C(), "")
	firstItem := o.item
	o.item = "00000000-0000-4000-8000-000000006161"
	bStart := o.at.Add(time.Second)
	o.add(time.Second, 1, "execution", "queued", flowevent.KindWaiting, "")
	o.item = firstItem
	o.delivered(1)
	o.item = "00000000-0000-4000-8000-000000006161"
	o.add(time.Second, 1, "execution", "claim", flowevent.KindStarted, "").add(time.Minute, 1, "execution", "candidate", C(), "").delivered(1)
	doc = Factory(o.events, Status{}, o.at)
	if doc.Lots.Count != 2 || doc.Lots.Deliveries[0].LeadTimeMs != ms(o.at.Sub(bStart)) {
		t.Fatalf("%+v", doc.Lots.Deliveries)
	}
}

// A replaced work item's late stop never ends the flow, even before the
// newer work item is queued; an event at an incident's own instant does not
// resolve it, whatever their order.
func TestFactoryLateStopBeforeTheNewerWorkItemQueuesAndSameInstantIncidents(t *testing.T) {
	b := newFB(t, 32).admitted().add(time.Second, 1, "execution", "queued", flowevent.KindWaiting, "")
	older := b.item
	b.item = "00000000-0000-4000-8000-000000003232"
	b.add(time.Minute, 0, "admission", "decision", flowevent.KindCompleted, "", "decision", "accepted").
		add(time.Second, 1, "planning", "work-item", flowevent.KindCompleted, "")
	b.item = older
	b.add(time.Second, 1, "execution", "stop", flowevent.KindStoppedSafely, "authority-revoked")
	if f := classifyOne(t, b); f.Outcome != OutcomeInProgress || f.Station != "generation" {
		t.Fatalf("%+v", f)
	}
	for issue := 70; issue < 120; issue++ {
		s := newFB(t, issue).admitted().add(time.Second, 1, "execution", "queued", flowevent.KindWaiting, "").
			add(time.Second, 1, "execution", "claim", flowevent.KindStarted, "").
			add(time.Second, 1, "execution", "tool-call", flowevent.KindDegraded, "tool-error").
			add(0, 1, "execution", "model-call", flowevent.KindProgressed, "")
		doc := Factory(s.events, Status{}, s.at)
		list := append([]flowevent.Event(nil), s.events...)
		flowevent.Sort(list)
		if list[len(list)-1].Kind != flowevent.KindProgressed {
			continue // the progressed event must sort after the incident
		}
		if doc.Incidents.Total != 1 || doc.Incidents.Open != 1 {
			t.Fatalf("%+v", doc.Incidents)
		}
		return
	}
	t.Fatal("no ordering with the moving event after the incident")
}

// End to end since migration 0050: a journal refusal with its stop record
// derives a verdict whose decide reason is the factory cause, ended at the
// stop time; a refusal recorded before 0050 stays reason-not-recorded.
func TestFactoryCauseFromDerivedStopRecord(t *testing.T) {
	base := time.Date(2026, 12, 1, 8, 20, 32, 0, time.UTC)
	stopped := base.Add(3*time.Minute + 40*time.Second)
	done := base.Add(6 * time.Second)
	j := store.FlowJournal{ObservedAt: base.Add(time.Hour)}
	for i, decision := range []string{"no-test-change", ""} {
		item := "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2" + strconv.Itoa(i)
		v := store.FlowVerdict{ID: "v" + strconv.Itoa(i), FlowLink: store.FlowLink{WorkItem: item, Attempt: 1, Repository: "example/app"}, State: "failed",
			Reason: "comparison-failed", Cleanup: "complete", CreatedAt: base, ExpiresAt: base.Add(30 * time.Minute), Candidate: "execution-" + strconv.Itoa(i), Decision: decision}
		if decision != "" {
			v.StoppedAt = &stopped
		}
		j.Verifications = append(j.Verifications, v)
		j.VerificationEffects = append(j.VerificationEffects, store.FlowEffect{Parent: v.ID, Kind: "tests", CreatedAt: base.Add(time.Second), CompletedAt: &done})
	}
	doc := Factory(Derive(j, DeriveOptions{}), Status{}, j.ObservedAt)
	causes := map[string]FactoryFlow{}
	for _, f := range doc.Flows {
		causes[f.Cause] = f
	}
	if f, ok := causes["no-test-change"]; !ok || f.Category != "verification-refused" || !f.Decided.Time.Equal(stopped) {
		t.Fatalf("%+v", doc.Flows)
	}
	if f, ok := causes[CauseNotRecorded]; !ok || !f.Decided.Time.Equal(done) {
		t.Fatalf("%+v", doc.Flows)
	}
}

// A stuck queue is the bottleneck: twenty flows waiting three hours at
// verification outweigh their generation time, and the line flags them
// stale.
func TestFactoryStuckQueueIsTheBottleneck(t *testing.T) {
	var events []flowevent.Event
	var end time.Time
	for i := 0; i < 20; i++ {
		b := newFB(t, 200+i).admitted().stage(1, "execution", C(), "").add(time.Second, 1, "verification", "queued", flowevent.KindWaiting, "")
		events = append(events, b.events...)
		if b.at.After(end) {
			end = b.at
		}
	}
	doc := FactoryWith(events, Status{}, end.Add(3*time.Hour), 10*time.Minute)
	b := doc.Bottleneck
	if b == nil || b.Station != "verification" || b.StaleWaiting != 20 || b.Share < 0.9 {
		t.Fatalf("%+v", b)
	}
}

// History truncated by the hub: an older work item whose only retained
// event is its late stop never replaces the newer one, so the newer one's
// refusal still decides the flow.
func TestFactoryTruncatedOlderWorkItemNeverLooksNewer(t *testing.T) {
	b := newFB(t, 33).admitted().stage(1, "execution", C(), "").stage(1, "verification", flowevent.KindFailed, "comparison-failed", "decision", "no-test-change")
	newer := b.item
	b.item = "00000000-0000-4000-8000-000000003333"
	b.add(time.Second, 1, "execution", "stop", flowevent.KindStoppedSafely, "authority-revoked").
		add(time.Second, 1, "execution", "cleanup", flowevent.KindQuarantined, "cleanup-uncertain")
	b.item = newer
	f := classifyOne(t, b)
	if f.Outcome != OutcomeFailed || f.Category != "verification-refused" || f.Cause != "no-test-change" || f.Interruptions != 1 {
		t.Fatalf("%+v", f)
	}
	// Alone in the flow, such a stop still decides it.
	only := newFB(t, 34).add(0, 1, "execution", "stop", flowevent.KindStoppedSafely, "authority-revoked")
	if f := classifyOne(t, only); f.Category != "generation-stopped" {
		t.Fatalf("%+v", f)
	}
}

// A merge without a work item, after a delivery with no work in between,
// measures its lead time from the flow's first event, never from the zero
// time.
func TestFactoryLeadTimeZeroGuard(t *testing.T) {
	b := newFB(t, 62).admitted().stage(1, "execution", C(), "").delivered(1)
	b.item = ""
	b.add(time.Second, 1, "merge", "verdict", C(), "")
	doc := Factory(b.events, Status{}, b.at)
	if doc.Lots.Count != 2 || doc.Lots.Deliveries[0].LeadTimeMs != ms(b.at.Sub(b.events[0].Time)) {
		t.Fatalf("%+v", doc.Lots.Deliveries)
	}
}

// An admission refusal of a new revision while a work item runs does not
// end the flow: the work is still running.
func TestFactoryAdmissionRefusalWhileWorkRuns(t *testing.T) {
	b := newFB(t, 35).admitted().add(time.Second, 1, "execution", "queued", flowevent.KindWaiting, "").
		add(time.Second, 1, "execution", "claim", flowevent.KindStarted, "").
		add(time.Minute, 0, "admission", "decision", flowevent.KindFailed, "rejected", "decision", "rejected", "risk", "low")
	if f := classifyOne(t, b); f.Outcome != OutcomeInProgress || f.Station != "generation" || f.State != "working" || f.Interruptions != 1 {
		t.Fatalf("%+v", f)
	}
}

// A forwarded repair whose child never started does not make the flow
// repaired.
func TestFactoryForwardedRepairWithoutChildIsNotARepair(t *testing.T) {
	b := newFB(t, 36).admitted().stage(1, "execution", C(), "").stage(1, "verification", flowevent.KindFailed, "comparison-failed", "decision", "candidate-failed").
		add(time.Minute, 1, "verification", "repair", flowevent.KindProgressed, "", "status", "forwarded").
		add(time.Hour, 1, "verification", "repair", flowevent.KindStoppedSafely, "expired", "status", "expired")
	f := classifyOne(t, b)
	if f.Repaired || f.Category != "repair-stopped" || f.Cause != "expired" {
		t.Fatalf("%+v", f)
	}
}

// Late events of a replaced work item neither reopen, block nor unblock the
// flow, and are not open waits.
func TestFactoryLateEventsOfAReplacedWorkItem(t *testing.T) {
	b := newFB(t, 37).admitted().add(time.Second, 1, "execution", "queued", flowevent.KindWaiting, "")
	older := b.item
	b.item = "00000000-0000-4000-8000-000000003737"
	newer := b.item
	b.add(time.Minute, 0, "admission", "decision", flowevent.KindCompleted, "", "decision", "accepted").
		add(time.Second, 1, "planning", "work-item", flowevent.KindCompleted, "").
		add(time.Second, 1, "execution", "queued", flowevent.KindWaiting, "")
	b.item = older
	b.add(time.Second, 1, "execution", "claim", flowevent.KindStarted, "").
		add(time.Second, 1, "execution", "lease", flowevent.KindBlocked, "lease-lapsed").
		add(time.Second, 1, "verification", "queued", flowevent.KindWaiting, "")
	if f := classifyOne(t, b); f.Outcome != OutcomeInProgress || f.State != "queued" || f.Station != "generation" {
		t.Fatalf("late block of the replaced item: %+v", f)
	}
	doc := Factory(b.events, Status{}, b.at.Add(time.Minute))
	if v := doc.Stations[3]; v.Waiting != 0 {
		t.Fatalf("replaced item's late queue counted %+v", v)
	}
	b.item = newer
	b.add(time.Second, 1, "execution", "claim", flowevent.KindStarted, "").
		add(time.Minute, 1, "execution", "lease", flowevent.KindBlocked, "lease-lapsed")
	b.item = older
	b.add(time.Second, 1, "execution", "stop", flowevent.KindStoppedSafely, "expired")
	if f := classifyOne(t, b); f.Outcome != OutcomeInProgress || f.State != "blocked" {
		t.Fatalf("replaced item's stop cleared the newer block: %+v", f)
	}
	b.item = newer
	b.add(time.Minute, 1, "execution", "stop", flowevent.KindStoppedSafely, "expired")
	if f := classifyOne(t, b); f.Outcome != OutcomeFailed || f.Category != "generation-stopped" {
		t.Fatalf("newer item's stop did not decide: %+v", f)
	}
}

// The same history always gives the same station, whatever the map order.
func TestFactoryInProgressStationIsDeterministic(t *testing.T) {
	b := newFB(t, 38).add(0, 0, "intake", "observed", flowevent.KindCompleted, "")
	at := b.at.Add(time.Minute)
	for i, stage := range []string{"verification", "review", "publication"} {
		b.item = "00000000-0000-4000-8000-00000000383" + strconv.Itoa(i)
		b.at = at
		b.add(0, 1, stage, "verdict", flowevent.KindCompleted, "")
	}
	first := classifyOne(t, b)
	for i := 0; i < 50; i++ {
		if f := classifyOne(t, b); f.Station != first.Station || f.State != first.State {
			t.Fatalf("%s/%s then %s/%s", first.Station, first.State, f.Station, f.State)
		}
	}
}

// A stale-wait marker belongs to its own wait: a new queue of the same run
// is measured against the threshold again.
func TestFactoryStaleMarkerBelongsToItsWait(t *testing.T) {
	b := newFB(t, 39).admitted().stage(1, "execution", C(), "").
		add(time.Second, 1, "verification", "queued", flowevent.KindWaiting, "").
		add(15*time.Minute, 1, "verification", "queued", flowevent.KindWaiting, "stale-wait").
		add(5*time.Minute, 1, "verification", "claim", flowevent.KindStarted, "").
		add(time.Minute, 1, "verification", "queued", flowevent.KindWaiting, "")
	doc := FactoryWith(b.events, Status{}, b.at.Add(time.Minute), 10*time.Minute)
	if v := doc.Stations[3]; v.Waiting != 1 || v.StaleWaiting != 0 || v.QueueTotalMs != 20*60000+60000 {
		t.Fatalf("%+v", v)
	}
}

// A merge resolves an incident at its own instant even after the issue was
// reopened, and never one that came after it.
func TestFactoryRetainedMergeResolvesIncidentsAfterReopen(t *testing.T) {
	b := newFB(t, 52).admitted().stage(1, "execution", C(), "").delivered(1)
	merged := b.at
	b.add(0, 1, "merge", "cleanup", flowevent.KindQuarantined, "cleanup-uncertain")
	b.item = "00000000-0000-4000-8000-000000005252"
	b.add(time.Hour, 0, "intake", "observed", flowevent.KindCompleted, "").
		add(time.Second, 0, "admission", "decision", flowevent.KindCompleted, "", "decision", "accepted").
		add(time.Second, 1, "planning", "work-item", flowevent.KindCompleted, "").
		add(time.Second, 1, "execution", "queued", flowevent.KindWaiting, "").
		add(time.Second, 1, "execution", "queued", flowevent.KindWaiting, "stale-wait")
	doc := Factory(b.events, Status{}, b.at)
	if doc.Flows[0].Outcome != OutcomeInProgress || doc.Incidents.Total != 2 || doc.Incidents.Open != 1 {
		t.Fatalf("%+v", doc.Incidents)
	}
	for _, i := range doc.Incidents.Items {
		if i.Diagnostic == "cleanup-uncertain" && (!i.Resolved || !i.ResolvedAt.Equal(merged)) {
			t.Fatalf("%+v", i)
		}
	}
}

// A block belongs to its work item: a replaced item's earlier block does not
// block the newer one, and a lane event (a new admission) does not unblock a
// work item.
func TestFactoryBlocksBelongToTheirWorkItem(t *testing.T) {
	b := newFB(t, 53).admitted().add(time.Second, 1, "execution", "queued", flowevent.KindWaiting, "").
		add(time.Second, 1, "execution", "claim", flowevent.KindStarted, "").
		add(time.Minute, 1, "execution", "lease", flowevent.KindBlocked, "lease-lapsed").
		add(time.Minute, 0, "admission", "decision", flowevent.KindCompleted, "", "decision", "accepted")
	if f := classifyOne(t, b); f.State != "blocked" {
		t.Fatalf("a new admission unblocked the work item: %+v", f)
	}
	b.item = "00000000-0000-4000-8000-000000005353"
	b.add(time.Second, 1, "planning", "work-item", flowevent.KindCompleted, "").
		add(time.Second, 1, "execution", "queued", flowevent.KindWaiting, "")
	if f := classifyOne(t, b); f.State != "queued" || f.Station != "generation" {
		t.Fatalf("the replaced item's block blocks the newer one: %+v", f)
	}
}

// A person needed at admission blocks the flow until work moves again.
func TestFactoryLaneBlockEndsWithLaterWork(t *testing.T) {
	b := newFB(t, 54).add(0, 0, "intake", "observed", flowevent.KindCompleted, "").
		add(time.Second, 0, "admission", "decision", flowevent.KindBlocked, "needs-human", "decision", "needs-human")
	if f := classifyOne(t, b); f.State != "blocked" || f.Station != "admission" {
		t.Fatalf("%+v", f)
	}
	b.add(time.Hour, 0, "admission", "decision", flowevent.KindCompleted, "", "decision", "accepted").
		add(time.Second, 1, "planning", "work-item", flowevent.KindCompleted, "").
		add(time.Second, 1, "execution", "queued", flowevent.KindWaiting, "")
	if f := classifyOne(t, b); f.State != "queued" || f.Station != "generation" {
		t.Fatalf("%+v", f)
	}
}

// Issue #903: a work item planned as blocked (waiting for a person) is a
// blocked flow in progress, counted in Yield.Blocked and in no rate's
// denominator, until its work starts.
func TestFactoryBlockedPlanIsBlocked(t *testing.T) {
	plan := func(issue int, status string) *fb {
		return newFB(t, issue).add(0, 0, "intake", "observed", flowevent.KindCompleted, "").
			add(time.Second, 0, "admission", "decision", flowevent.KindCompleted, "", "decision", "accepted").
			add(time.Second, 1, "planning", "work-item", flowevent.KindCompleted, "", "status", status)
	}
	blocked, ready := plan(60, "blocked"), plan(61, "ready")
	if f := classifyOne(t, blocked); f.Outcome != OutcomeInProgress || f.State != "blocked" || f.Station != "generation" {
		t.Fatalf("blocked plan %+v", f)
	}
	if f := classifyOne(t, ready); f.Outcome != OutcomeInProgress || f.State != "queued" || f.Station != "generation" {
		t.Fatalf("ready plan %+v", f)
	}
	doc := Factory(append(append([]flowevent.Event(nil), blocked.events...), ready.events...), Status{}, blocked.at.Add(time.Hour))
	y := doc.Yield
	if y.Flows != 2 || y.InProgress != 2 || y.Blocked != 1 || y.Terminal != 0 || y.Delivered != 0 || y.Failed != 0 || y.SuccessRate != nil || y.FirstPassYield != nil {
		t.Fatalf("%+v", y)
	}
	// Once its work is queued, the flow is queued again.
	blocked.add(time.Minute, 1, "execution", "queued", flowevent.KindWaiting, "")
	if f := classifyOne(t, blocked); f.State != "queued" || f.Station != "generation" {
		t.Fatalf("dispatched blocked plan %+v", f)
	}
}

// Issue #903: a replaced work item's late merge still delivers the flow; it
// is the only late event of a replaced item that is not skipped.
func TestFactoryReplacedWorkItemsLateMergeIsADelivery(t *testing.T) {
	b := newFB(t, 62).admitted().stage(1, "execution", C(), "").stage(1, "verification", flowevent.KindCompleted, "").
		stage(1, "review", flowevent.KindCompleted, "").stage(1, "publication", flowevent.KindCompleted, "").
		add(time.Second, 1, "merge", "queued", flowevent.KindWaiting, "").add(time.Second, 1, "merge", "claim", flowevent.KindStarted, "")
	older := b.item
	b.item = "00000000-0000-4000-8000-000000006262"
	b.add(time.Second, 0, "intake", "observed", flowevent.KindCompleted, "").
		add(time.Second, 0, "admission", "decision", flowevent.KindCompleted, "", "decision", "accepted").
		add(time.Second, 1, "planning", "work-item", flowevent.KindCompleted, "").
		add(time.Second, 1, "execution", "queued", flowevent.KindWaiting, "")
	b.item = older
	b.add(time.Minute, 1, "merge", "verdict", flowevent.KindCompleted, "")
	doc := Factory(b.events, Status{}, b.at.Add(time.Minute))
	f := doc.Flows[0]
	if f.Outcome != OutcomeDelivered || f.Station != "merge" || doc.Yield.Delivered != 1 || doc.Lots.Count != 1 || len(doc.Lots.Deliveries) != 1 {
		t.Fatalf("late merge of the replaced item %+v %+v", f, doc.Lots)
	}
}

// Failure groups that tie on count, category and cause (unclassified stops at
// two stations) are ordered by station, so every read gives the same bytes.
func TestFactoryFailuresTieOnStation(t *testing.T) {
	var events []flowevent.Event
	for i, stage := range []string{"verification", "execution", "publication", "review"} {
		b := newFB(t, 700+i)
		b.admitted().stage(1, "execution", flowevent.KindCompleted, "").add(time.Minute, 1, stage, "probe", flowevent.KindFailed, "")
		events = append(events, b.events...)
	}
	want := []string{"generation", "publication", "review", "verification"}
	for run := 0; run < 50; run++ {
		doc := Factory(events, Status{Source: "fixture"}, time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC))
		if len(doc.Failures) != len(want) {
			t.Fatalf("failures %+v", doc.Failures)
		}
		for i, f := range doc.Failures {
			if f.Category != CategoryUnclassified || f.Cause != CauseUnknown || f.Count != 1 || f.Station != want[i] {
				t.Fatalf("run %d: failures %+v", run, doc.Failures)
			}
		}
	}
}
