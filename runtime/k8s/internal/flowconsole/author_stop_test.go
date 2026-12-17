package flowconsole

import (
	"fmt"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// authorStopJournal is the hb6dw quarkus-super-heroes#93 shape (issue
// #1356): an issue refused at admission pending an edit of its author
// (needs-clarification), another refused as too large
// (requires-decomposition), and one waiting for a person the installation
// names (needs-human). With resumed, #93's author edited the issue and its
// new revision was admitted.
func authorStopJournal(resumed bool) store.FlowJournal {
	base := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	at := func(m float64) time.Time { return base.Add(time.Duration(m * float64(time.Minute))) }
	const repo = "example/heroes"
	j := store.FlowJournal{ObservedAt: at(30)}
	intake := func(issue int, m float64, generation int64) {
		j.Intake = append(j.Intake, store.FlowIntake{Repository: repo, Issue: issue, Generation: generation, ObservedAt: at(m)})
	}
	admission := func(issue int, m float64, decision, risk string) {
		j.Admissions = append(j.Admissions, store.FlowAdmission{Repository: repo, Issue: issue, Decision: decision, Risk: risk, CreatedAt: at(m - 0.05), UpdatedAt: at(m)})
	}
	intake(93, 0, 1)
	admission(93, 0.5, "needs-clarification", "low")
	intake(94, 1, 1)
	admission(94, 2, "requires-decomposition", "low")
	intake(95, 3, 1)
	admission(95, 3.5, "needs-human", "high")
	if resumed {
		intake(93, 20, 2)
		admission(93, 20.5, "accepted", "low")
	}
	return j
}

// An admission decision awaiting the author ends the flow as an early,
// unresolved admission-refused stop with the decision as its cause: decided,
// in earlyStops, in both rates' denominators and a refusal of the admission
// station, still listed as an andon incident. needs-human stays a blocked
// flow in progress.
func TestAdmissionAwaitingAuthorIsAnEarlyStop(t *testing.T) {
	j := authorStopJournal(false)
	doc := Factory(Derive(j, DeriveOptions{}), Status{}, j.ObservedAt)
	for issue, cause := range map[int]string{93: "needs-clarification", 94: "requires-decomposition"} {
		f := flowOf(t, doc, issue)
		if f.Outcome != OutcomeFailed || f.Category != "admission-refused" || f.Station != "admission" || f.Cause != cause || f.State != "" {
			t.Fatalf("#%d %+v", issue, f)
		}
		v := f.Funnel
		if v == nil || v.Class != StopAdmissionRefused || v.Phase != PhaseEarly || v.Resolved || v.Held || v.Reached != "" || v.CostMs == nil {
			t.Fatalf("#%d funnel %+v", issue, v)
		}
		if f.Progress.StoppedAt != MilestoneAdmitted || f.Progress.Cause != cause {
			t.Fatalf("#%d progress %+v", issue, f.Progress)
		}
	}
	if v := flowOf(t, doc, 93).Funnel; *v.CostMs != 30000 {
		t.Fatal("cost", *v.CostMs)
	}
	person := flowOf(t, doc, 95)
	if person.Outcome != OutcomeInProgress || person.State != "blocked" || person.Station != "admission" || person.Funnel.Class != "" {
		t.Fatalf("needs-human %+v", person)
	}
	total := doc.Funnel.Total
	if total.Dispatched != 3 || total.Stopped != 2 || total.EarlyStops != 2 || total.LateStops != 0 || total.InProgress != 1 ||
		total.Decided != 2 || total.AlreadySatisfied != 0 || *total.Rate != 0 || *total.DecidedRate != 0 || *total.EarlyShare != 1 || total.EarlyCostMs != 30000+60000 {
		t.Fatalf("funnel %+v", total)
	}
	class := funnelStop(t, total, StopAdmissionRefused)
	if class.Count != 2 || class.Early != 2 || class.Late != 0 || class.Resolved || len(class.Causes) != 2 {
		t.Fatalf("class %+v", class)
	}
	for _, c := range class.Causes {
		if (c.Cause != "needs-clarification" && c.Cause != "requires-decomposition") || c.Count != 1 {
			t.Fatalf("causes %+v", class.Causes)
		}
	}
	if y := doc.Yield; y.Failed != 2 || y.InProgress != 1 || y.Blocked != 1 || y.Terminal != 2 {
		t.Fatalf("yield %+v", y)
	}
	for _, s := range doc.Stations {
		if s.Station == "admission" && (s.Refused != 2 || s.Stopped != 0) {
			t.Fatalf("station %+v", s)
		}
	}
	// The console cannot see whether admission feedback reached the author,
	// so every block stays an incident for the operator.
	if doc.Incidents.Total != 3 || doc.Incidents.Open != 3 {
		t.Fatalf("incidents %+v", doc.Incidents)
	}
	// /api/funnel reads the same.
	if got := Funnel(Derive(j, DeriveOptions{}), Status{}, j.ObservedAt, FunnelFilter{}).Funnel; got.EarlyStops != 2 || got.Decided != 2 {
		t.Fatalf("/api/funnel %+v", got)
	}
}

// The author edits the issue and admission accepts the new revision: the
// flow is in progress again, in a new cycle dispatched at the new revision's
// intake, and the stop no longer counts.
func TestAdmissionAwaitingAuthorResumesInANewCycle(t *testing.T) {
	j := authorStopJournal(true)
	doc := Factory(Derive(j, DeriveOptions{}), Status{}, j.ObservedAt)
	f := flowOf(t, doc, 93)
	if f.Outcome != OutcomeInProgress || f.Funnel.Class != "" || f.Funnel.Reached != FunnelAdmitted || !f.Funnel.Dispatched.Equal(j.Intake[3].ObservedAt) {
		t.Fatalf("%+v %+v", f, f.Funnel)
	}
	total := doc.Funnel.Total
	if total.Stopped != 1 || total.EarlyStops != 1 || total.InProgress != 2 || total.Decided != 1 {
		t.Fatalf("funnel %+v", total)
	}
}

// A newer revision's needs-human decision replaces the author stop it
// answers: the flow is in progress, blocked on that decision, and the stop
// no longer counts.
func TestAdmissionAwaitingAuthorReplacedByALaterBlock(t *testing.T) {
	b := newFB(t, 98).add(0, 0, "intake", "observed", flowevent.KindCompleted, "").
		add(time.Second, 0, "admission", "decision", flowevent.KindBlocked, "needs-clarification", "decision", "needs-clarification").
		add(time.Hour, 0, "intake", "observed", flowevent.KindCompleted, "").
		add(time.Second, 0, "admission", "decision", flowevent.KindBlocked, "needs-human", "decision", "needs-human")
	doc := Factory(b.events, Status{}, b.at.Add(time.Minute))
	f := doc.Flows[0]
	if f.Outcome != OutcomeInProgress || f.State != "blocked" || f.Station != "admission" || f.Cause != "" || f.Funnel.Class != "" {
		t.Fatalf("%+v", f)
	}
	if total := doc.Funnel.Total; total.EarlyStops != 0 || total.Stopped != 0 || total.InProgress != 1 {
		t.Fatalf("funnel %+v", total)
	}
	// A further edit awaiting the author again stops it again.
	b.add(time.Hour, 0, "intake", "observed", flowevent.KindCompleted, "").
		add(time.Second, 0, "admission", "decision", flowevent.KindBlocked, "requires-decomposition", "decision", "requires-decomposition")
	if f := classifyOne(t, b); f.Outcome != OutcomeFailed || f.Cause != "requires-decomposition" {
		t.Fatalf("%+v", f)
	}
}

// A decision awaiting the author does not end a flow whose work still runs
// (it blocks it, as before) nor one already delivered (a merged issue's later
// revision).
func TestAdmissionAwaitingAuthorLeavesRunningAndDeliveredFlows(t *testing.T) {
	running := newFB(t, 96).admitted().add(time.Second, 1, "execution", "queued", flowevent.KindWaiting, "").
		add(time.Second, 1, "execution", "claim", flowevent.KindStarted, "").
		add(time.Second, 0, "admission", "decision", flowevent.KindBlocked, "requires-decomposition", "decision", "requires-decomposition")
	if f := classifyOne(t, running); f.Outcome != OutcomeInProgress || f.State != "blocked" || f.Station != "generation" {
		t.Fatalf("running %+v", f)
	}
	delivered := newFB(t, 97).admitted().stage(1, "execution", flowevent.KindCompleted, "").delivered(1).
		add(time.Second, 0, "admission", "decision", flowevent.KindBlocked, "needs-clarification", "decision", "needs-clarification")
	if f := classifyOne(t, delivered); f.Outcome != OutcomeDelivered {
		t.Fatalf("delivered %+v", f)
	}
}

// The journal the console reads (admissions and intake revisions, the
// console's own role): the #93 shape is an early admission-refused stop.
func TestJournalAdmissionAwaitingAuthorIsAnEarlyStop(t *testing.T) {
	f := newJournalFixture(t)
	f.seed(t,
		fmt.Sprintf(`INSERT INTO intake_revisions(repository,issue_number,revision,generation,config_digest,event_id,payload,observed_at) VALUES('%s',93,'r1',1,'%s','%s','\x01',%s)`,
			f.repository, digest(1), digest(f.repository, 93), f.at(-10)),
		fmt.Sprintf(`INSERT INTO admissions(repository,issue_number,issue_revision,decision,risk,policy_version,correlation_id,created_at,updated_at) VALUES('%s',93,'r1:1','needs-clarification','low','v1','c',%s,%s)`,
			f.repository, f.at(-9.5), f.at(-9.5)))
	var events []flowevent.Event
	for _, list := range f.derive(t) {
		events = append(events, list...)
	}
	doc := Factory(events, Status{}, f.now)
	flow := flowOf(t, doc, 93)
	if flow.Outcome != OutcomeFailed || flow.Category != "admission-refused" || flow.Cause != "needs-clarification" ||
		flow.Funnel.Class != StopAdmissionRefused || flow.Funnel.Phase != PhaseEarly || *flow.Funnel.CostMs != 30000 {
		t.Fatalf("%+v %+v", flow, flow.Funnel)
	}
	if total := doc.Funnel.Total; total.EarlyStops != 1 || total.Decided != 1 || total.InProgress != 0 {
		t.Fatalf("funnel %+v", total)
	}
}
