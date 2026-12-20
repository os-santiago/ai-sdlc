package stopfeedback

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/admissionfeedback"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/failuresummary"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

func code(n int) *int { return &n }

// Each stop is named only from enumerated journal values (#1327).
func TestClassifyNamesTheStopFromJournalValuesOnly(t *testing.T) {
	g := func(attempt int, reason string, exit *int, repair string) store.StopCandidate {
		return store.StopCandidate{Stage: store.StopStageGeneration, Attempt: attempt, StopReason: reason, ExitCode: exit, RepairKind: repair}
	}
	v := func(reason string) store.StopCandidate {
		return store.StopCandidate{Stage: store.StopStageVerification, Attempt: 1, StopReason: "candidate-captured", VerificationReason: reason}
	}
	vs := func(reason, decision, review, evidence string) store.StopCandidate {
		c := v(reason)
		c.VerificationDecision, c.Review, c.Evidence = decision, review, evidence
		return c
	}
	for name, c := range map[string]struct {
		in   store.StopCandidate
		want string
	}{
		"initial no change":                  {g(1, "uncertain", code(candidate.NoChangeExitCode), ""), GenerationNoChange},
		"verification repair no change":      {g(2, "uncertain", code(candidate.NoChangeExitCode), "verification"), RepairNoChange},
		"repair unchanged tree":              {g(2, "capture-repair-unchanged-tree", nil, "review"), RepairNoChange},
		"review repair no change":            {g(2, "uncertain", code(candidate.NoChangeExitCode), "review"), GenerationStopped},
		"later non-repair attempt no change": {g(2, "uncertain", code(candidate.NoChangeExitCode), ""), GenerationStopped},
		"step budget without change":         {g(1, "uncertain", code(candidate.StepBudgetExitCode), ""), GenerationStopped},
		"crash":                              {g(1, "uncertain", code(1), ""), GenerationStopped},
		"no exit observed":                   {g(1, "uncertain", nil, ""), GenerationStopped},
		"expired":                            {g(1, "expired", nil, ""), GenerationStopped},
		"capture refused":                    {g(1, "capture-delta-build", nil, ""), GenerationStopped},
		"captured is no stop":                {g(1, "candidate-captured", nil, ""), ""},
		"withdrawn authority":                {g(1, "authority-revoked", nil, ""), ""},
		"verification comparison":            {v("comparison-failed"), VerificationRefused},
		// Issue #1371: an unconfirmed already-satisfied decision, by its
		// stop record's decision, review and evidence. Issue #1374: the
		// evidence kind selects the stop, so modified files get their own
		// wording.
		"already satisfied disagreed new tests (#103)": {vs("comparison-failed", "no-failing-test", "disagreed", "new-tests"), AlreadySatisfiedUnconfirmed},
		"already satisfied disagreed modified files":   {vs("comparison-failed", "no-failing-test", "disagreed", "modified-files"), AlreadySatisfiedUnconfirmedModified},
		"already satisfied uncertain review":           {vs("comparison-failed", "no-failing-test", "uncertain", "new-tests"), AlreadySatisfiedUnconfirmed},
		"already satisfied not asked":                  {vs("comparison-failed", "no-failing-test", "not-asked", "modified-files"), AlreadySatisfiedUnconfirmedModified},
		"plain no-failing-test":                        {vs("comparison-failed", "no-failing-test", "", ""), VerificationRefused},
		"no-failing-test without evidence":             {vs("comparison-failed", "no-failing-test", "disagreed", ""), VerificationRefused},
		"no-failing-test unknown evidence":             {vs("comparison-failed", "no-failing-test", "disagreed", "made-up"), VerificationRefused},
		"no-failing-test unknown review":               {vs("comparison-failed", "no-failing-test", "maybe", "new-tests"), VerificationRefused},
		"confirmed review":                             {vs("comparison-failed", "no-failing-test", "confirmed", "new-tests"), VerificationRefused},
		"other decision with detail":                   {vs("comparison-failed", "no-test-change", "disagreed", "new-tests"), VerificationRefused},
		"regression":                                   {vs("comparison-failed", "regression", "", ""), VerificationRefused},
		"detail on an uncertain stop":                  {vs("uncertain", "no-failing-test", "disagreed", "new-tests"), VerificationStopped},
		// Issue #1353: a module-mismatch refusal, by its stop record's
		// decision.
		"module mismatch":            {vs("comparison-failed", "module-mismatch", "", ""), ModuleMismatch},
		"module mismatch, uncertain": {vs("uncertain", "module-mismatch", "", ""), VerificationStopped},
		"verification rejected":      {v("rejected"), VerificationStopped},
		"verification uncertain":     {v("uncertain"), VerificationStopped},
		"verification expired":       {v("expired"), VerificationStopped},
		"verification revoked":       {v("revoked"), ""},
		"review criterion conflict":  {store.StopCandidate{Stage: store.StopStageReview, Attempt: 1, ReviewReason: store.ReviewCriterionConflict}, CriterionConflict},
		// Issue #1504: StopFeedbackCandidates returns a request for changes
		// only once no review repair can follow it.
		"review request changes":          {store.StopCandidate{Stage: store.StopStageReview, Attempt: 2, ReviewReason: "request-changes"}, ReviewChangesRequested},
		"request changes on verification": {store.StopCandidate{Stage: store.StopStageVerification, VerificationReason: "request-changes"}, ""},
		"review budget exhausted":         {store.StopCandidate{Stage: store.StopStageReview, Attempt: 1, ReviewReason: "review-budget-exhausted"}, ""},
		"review uncertain":                {store.StopCandidate{Stage: store.StopStageReview, Attempt: 1, ReviewReason: "uncertain"}, ""},
		"review without reason":           {store.StopCandidate{Stage: store.StopStageReview}, ""},
		"conflict reason on verification": {store.StopCandidate{Stage: store.StopStageVerification, VerificationReason: store.ReviewCriterionConflict}, ""},
		"unknown stage":                   {store.StopCandidate{Stage: "publication", ReviewReason: store.ReviewCriterionConflict}, ""},
	} {
		if got := Classify(c.in); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
		if c.want != "" && Stage(c.want) != c.in.Stage {
			t.Errorf("%s: stage %q", name, Stage(c.want))
		}
	}
}

// The comment is a fixed template: the marker, the stop in plain words, what
// the author can do and how to retry, nothing else (#1327).
func TestBodyRendersOnlyFixedTemplates(t *testing.T) {
	for _, stop := range []string{GenerationNoChange, RepairNoChange, GenerationStopped, VerificationRefused, VerificationStopped, CriterionConflict, AlreadySatisfiedUnconfirmed, AlreadySatisfiedUnconfirmedModified, ModuleMismatch, ReviewChangesRequested} {
		body, err := Body(stop)
		if err != nil || !strings.HasPrefix(body, Marker+"\n") || len(body) > admissionfeedback.MaxBody {
			t.Fatal(stop, err)
		}
		again, _ := Body(stop)
		if again != body {
			t.Fatal("not deterministic", stop)
		}
		for _, want := range []string{"at " + Stage(stop) + ".**", "Stop: `" + stop + "`.", "What you can do:", "remove the trigger label", DocsURL} {
			if !strings.Contains(body, want) {
				t.Fatal(stop, "missing", want)
			}
		}
		if strings.Contains(body, "@") {
			t.Fatal(stop, "mention")
		}
	}
	if b, _ := Body(GenerationNoChange); !strings.Contains(b, "finished without proposing a change") || !strings.Contains(b, "acceptance criteria") {
		t.Fatal("generation-no-change wording", b)
	}
	// The criterion-conflict wording is fixed: it tells the author to
	// reconcile the criteria and carries no reviewer text (issue #1022).
	if b, _ := Body(CriterionConflict); !strings.Contains(b, "at review.**") || !strings.Contains(b, "Stop: `criterion-conflict`.") ||
		!strings.Contains(b, "Reconcile the acceptance criteria") || !strings.Contains(b, "No repair was attempted") {
		t.Fatal("criterion-conflict wording", b)
	}
	// The review-changes-requested wording is fixed (issue #1504): the
	// review found the change incomplete or incorrect against the criteria,
	// no repair is left, the author makes the criteria cover edge cases,
	// and the operator can see the enumerated findings. It carries no
	// reviewer text and names no finding.
	if b, _ := Body(ReviewChangesRequested); !strings.Contains(b, "at review.**") || !strings.Contains(b, "Stop: `review-changes-requested`.") ||
		!strings.Contains(b, "incomplete or incorrect against the acceptance criteria") || !strings.Contains(b, "no repair is left") ||
		!strings.Contains(b, "cover the edge cases") || !strings.Contains(b, "flow console") || strings.Contains(b, "FINDING") {
		t.Fatal("review-changes-requested wording", b)
	}
	// The already-satisfied-unconfirmed wording is fixed: the tests already
	// pass on the current code, the independent check did not confirm it,
	// and the author closes the issue or adds a criterion that fails today;
	// it never asks to make the criteria observable (issue #1371).
	if b, _ := Body(AlreadySatisfiedUnconfirmed); !strings.Contains(b, "at verification.**") || !strings.Contains(b, "Stop: `already-satisfied-unconfirmed`.") ||
		!strings.Contains(b, "already pass on the current code") || !strings.Contains(b, "The independent check did not confirm it") ||
		!strings.Contains(b, "close the issue") || !strings.Contains(b, "add an acceptance criterion that fails today") || strings.Contains(b, "observable") {
		t.Fatal("already-satisfied-unconfirmed wording", b)
	}
	// The modified-files stop says the existing tests were only updated,
	// never written for the criteria (issue #1374); the rest of the comment
	// is the already-satisfied-unconfirmed one.
	if b, _ := Body(AlreadySatisfiedUnconfirmedModified); !strings.Contains(b, "at verification.**") || !strings.Contains(b, "Stop: `already-satisfied-unconfirmed-modified`.") ||
		!strings.Contains(b, "Existing tests updated for these acceptance criteria already pass on the current code") || !strings.Contains(b, "The independent check did not confirm it") ||
		!strings.Contains(b, "close the issue") || strings.Contains(b, "written for these acceptance criteria") {
		t.Fatal("already-satisfied-unconfirmed-modified wording", b)
	}
	// The module-mismatch wording is fixed and names no module: the change
	// missed the declared module, and the author checks the declaration
	// (issue #1353).
	if b, _ := Body(ModuleMismatch); !strings.Contains(b, "at verification.**") || !strings.Contains(b, "Stop: `module-mismatch`.") ||
		!strings.Contains(b, "did not touch the module this issue declares") || !strings.Contains(b, "declare that module instead") {
		t.Fatal("module-mismatch wording", b)
	}
	// Every other verification refusal keeps the generic wording.
	if b, _ := Body(VerificationRefused); !strings.Contains(b, "Stop: `verification-refused`. Independent verification refused the proposed change: its tests did not demonstrate the acceptance criteria") ||
		!strings.Contains(b, "Make each acceptance criterion observable by a test") {
		t.Fatal("verification-refused wording", b)
	}
	for _, bad := range []string{"", "worker-exit-10", "request-changes", "generation-no-change ", "<script>"} {
		if _, err := Body(bad); err == nil {
			t.Fatal("rendered", bad)
		}
	}
}

type fakeJournal struct {
	candidates []store.StopCandidate
	recorded   []store.StopFeedback
	pending    []store.StopFeedback
	live       bool
	finished   map[string]int64
	sweepError error
	recordErr  error
	liveErr    error
	releaseErr error
	released   []store.StopFeedback
	// summaries maps a work item to its failure record; summaryErr fails
	// every summary read; summaryReads counts them.
	summaries    map[string][]byte
	summaryErr   error
	summaryReads int
}

func (j *fakeJournal) StopFeedbackFailureSummary(_ context.Context, f store.StopFeedback) ([]byte, error) {
	j.summaryReads++
	if j.summaryErr != nil {
		return nil, j.summaryErr
	}
	return j.summaries[f.WorkItem], nil
}

func (j *fakeJournal) StopFeedbackCandidates(context.Context, string) ([]store.StopCandidate, error) {
	return j.candidates, nil
}
func (j *fakeJournal) RecordStopFeedback(_ context.Context, f store.StopFeedback) (bool, error) {
	if j.recordErr != nil {
		return false, j.recordErr
	}
	j.recorded = append(j.recorded, f)
	j.pending = append(j.pending, f)
	return true, nil
}
func (j *fakeJournal) SweepStopFeedback(context.Context, string) (int64, error) {
	return 0, j.sweepError
}
func (j *fakeJournal) BeginStopFeedback(context.Context, string) (store.StopFeedback, bool, error) {
	if len(j.pending) == 0 {
		return store.StopFeedback{}, false, nil
	}
	f := j.pending[0]
	j.pending = j.pending[1:]
	return f, true, nil
}
func (j *fakeJournal) StopFeedbackLive(context.Context, store.StopFeedback) (bool, error) {
	if j.liveErr != nil {
		return false, j.liveErr
	}
	return j.live, nil
}
func (j *fakeJournal) ReleaseStopFeedback(_ context.Context, f store.StopFeedback) error {
	if j.releaseErr != nil {
		return j.releaseErr
	}
	j.released = append(j.released, f)
	j.pending = append(j.pending, f)
	return nil
}
func (j *fakeJournal) FinishStopFeedback(_ context.Context, _ store.StopFeedback, state string, id int64) error {
	if j.finished == nil {
		j.finished = map[string]int64{}
	}
	j.finished[state] = id
	return nil
}

type fakeCommenter struct {
	calls  int
	id     int64
	err    error
	number int
	body   string
}

func (c *fakeCommenter) Comment(ctx context.Context, fence admissionfeedback.Fence, number int, body string) (int64, error) {
	if fence(ctx) != nil {
		return 0, admissionfeedback.ErrNotSent
	}
	c.calls++
	c.number, c.body = number, body
	return c.id, c.err
}

func noChange() store.StopCandidate {
	return store.StopCandidate{Repository: "o/r", IssueNumber: 87, WorkItem: "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b", Attempt: 1, IntakeGeneration: 3,
		Stage: store.StopStageGeneration, StopReason: "uncertain", ExitCode: code(candidate.NoChangeExitCode), StoppedAt: time.Unix(1_800_000_000, 0)}
}

func TestSenderRecordsTheStopThenPostsOnce(t *testing.T) {
	on := func() bool { return true }
	cases := map[string]struct {
		live    bool
		id      int64
		err     error
		outcome string
		calls   int
	}{
		"sent":            {true, 99, nil, "sent", 1},
		"forge failure":   {true, 0, admissionfeedback.ErrForge, "uncertain", 1},
		"issue moved on":  {false, 0, nil, "superseded", 0},
		"refused locally": {true, 0, admissionfeedback.ErrNotSent, "superseded", 1},
	}
	for name, c := range cases {
		journal := &fakeJournal{candidates: []store.StopCandidate{noChange(), {Stage: store.StopStageGeneration, StopReason: "authority-revoked"}}, live: c.live}
		writer := &fakeCommenter{id: c.id, err: c.err}
		outcome, err := Sender{Journal: journal, Writer: writer, Repository: "o/r", Enabled: on}.Step(context.Background())
		if err != nil || outcome != c.outcome || writer.calls != c.calls || len(journal.finished) != 1 {
			t.Fatal(name, outcome, err, writer.calls, journal.finished)
		}
		// Only the classifiable stop is recorded, with its name and stage.
		if len(journal.recorded) != 1 || journal.recorded[0].Stop != GenerationNoChange || journal.recorded[0].Stage != store.StopStageGeneration ||
			journal.recorded[0].IntakeGeneration != 3 || journal.recorded[0].Attempt != 1 {
			t.Fatal(name, "recorded", journal.recorded)
		}
		if c.calls == 1 && (writer.number != 87 || !strings.HasPrefix(writer.body, Marker) || !strings.Contains(writer.body, "`generation-no-change`")) {
			t.Fatal(name, "wrong comment", writer.body)
		}
	}
	// Disabled, idle, a failed sweep or record: no forge call.
	writer := &fakeCommenter{id: 1}
	if outcome, err := (Sender{Journal: &fakeJournal{candidates: []store.StopCandidate{noChange()}, live: true}, Writer: writer, Repository: "o/r", Enabled: func() bool { return false }}).Step(context.Background()); err != nil || outcome != "disabled" {
		t.Fatal(outcome, err)
	}
	if outcome, err := (Sender{Journal: &fakeJournal{}, Writer: writer, Repository: "o/r", Enabled: on}).Step(context.Background()); err != nil || outcome != "idle" {
		t.Fatal(outcome, err)
	}
	if _, err := (Sender{Journal: &fakeJournal{candidates: []store.StopCandidate{noChange()}, live: true, sweepError: errors.New("x")}, Writer: writer, Repository: "o/r", Enabled: on}).Step(context.Background()); err == nil {
		t.Fatal("sweep failure ignored")
	}
	if _, err := (Sender{Journal: &fakeJournal{candidates: []store.StopCandidate{noChange()}, live: true, recordErr: errors.New("x")}, Writer: writer, Repository: "o/r", Enabled: on}).Step(context.Background()); err == nil {
		t.Fatal("record failure ignored")
	}
	if writer.calls != 0 {
		t.Fatal("forge called without a current intent")
	}
	// A journal row whose stop no longer renders is never sent.
	journal := &fakeJournal{pending: []store.StopFeedback{{Repository: "o/r", IssueNumber: 1, Stop: "retired-stop"}}, live: true}
	if outcome, err := (Sender{Journal: journal, Writer: writer, Repository: "o/r", Enabled: on}).Step(context.Background()); err != nil || outcome != "superseded" || writer.calls != 0 {
		t.Fatal(outcome, err)
	}
	if _, err := (Sender{}).Step(context.Background()); err == nil {
		t.Fatal("incomplete sender accepted")
	}
}

// The write fence re-reads the option: disabled after the step began, the
// send stops before the forge call and is superseded.
func TestSenderFenceRechecksTheOption(t *testing.T) {
	calls := 0
	enabled := func() bool { calls++; return calls == 1 }
	journal := &fakeJournal{candidates: []store.StopCandidate{noChange()}, live: true}
	writer := &fakeCommenter{id: 5}
	outcome, err := Sender{Journal: journal, Writer: writer, Repository: "o/r", Enabled: enabled}.Step(context.Background())
	if err != nil || outcome != "superseded" || writer.calls != 0 || calls != 2 {
		t.Fatal(outcome, err, writer.calls, calls)
	}
}

// A write fence whose currency read fails blocks the send without
// superseding the row: it returns to pending and the step fails, so the
// loop counts it; the next step sends it once (#1328 review).
func TestSenderFenceReadFailureRetriesInsteadOfSuperseding(t *testing.T) {
	on := func() bool { return true }
	journal := &fakeJournal{candidates: []store.StopCandidate{noChange()}, live: true, liveErr: errors.New("connection reset")}
	writer := &fakeCommenter{id: 7}
	outcome, err := Sender{Journal: journal, Writer: writer, Repository: "o/r", Enabled: on}.Step(context.Background())
	if err == nil || outcome != "" || writer.calls != 0 || len(journal.finished) != 0 || len(journal.released) != 1 {
		t.Fatal(outcome, err, writer.calls, journal.finished, journal.released)
	}
	journal.liveErr, journal.candidates = nil, nil
	outcome, err = Sender{Journal: journal, Writer: writer, Repository: "o/r", Enabled: on}.Step(context.Background())
	if err != nil || outcome != "sent" || writer.calls != 1 || journal.finished["sent"] != 7 {
		t.Fatal("retry", outcome, err, writer.calls, journal.finished)
	}
	if outcome, err = (Sender{Journal: journal, Writer: writer, Repository: "o/r", Enabled: on}).Step(context.Background()); err != nil || outcome != "idle" || writer.calls != 1 {
		t.Fatal("sent twice", outcome, err, writer.calls)
	}
	// A failed release still fails the step, never supersedes, never sends.
	journal = &fakeJournal{candidates: []store.StopCandidate{noChange()}, liveErr: errors.New("x"), releaseErr: errors.New("y")}
	writer = &fakeCommenter{id: 8}
	if outcome, err := (Sender{Journal: journal, Writer: writer, Repository: "o/r", Enabled: on}).Step(context.Background()); err == nil || outcome != "" || writer.calls != 0 || len(journal.finished) != 0 {
		t.Fatal("failed release", outcome, err, writer.calls, journal.finished)
	}
}

// Issue #1371: the #103 shape (a no-failing-test refusal recorded with
// review=disagreed evidence=new-tests) is recorded as
// already-satisfied-unconfirmed and posted once with its fixed template; a
// refusal without that detail keeps the generic verification-refused
// comment.
func TestSenderPostsTheAlreadySatisfiedTemplateOnce(t *testing.T) {
	refused := func(issue int, decision, review, evidence string) store.StopCandidate {
		return store.StopCandidate{Repository: "o/r", IssueNumber: issue, WorkItem: "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b", Attempt: 1, IntakeGeneration: 2,
			Stage: store.StopStageVerification, StopReason: "candidate-captured", VerificationReason: "comparison-failed",
			VerificationDecision: decision, Review: review, Evidence: evidence, StoppedAt: time.Unix(1_800_000_000, 0)}
	}
	for name, c := range map[string]struct {
		in         store.StopCandidate
		stop, want string
	}{
		"#103":            {refused(103, "no-failing-test", "disagreed", "new-tests"), AlreadySatisfiedUnconfirmed, "Tests written for these acceptance criteria already pass on the current code"},
		"modified files":  {refused(104, "no-failing-test", "uncertain", "modified-files"), AlreadySatisfiedUnconfirmedModified, "Existing tests updated for these acceptance criteria already pass on the current code"},
		"generic refusal": {refused(105, "regression", "", ""), VerificationRefused, "Make each acceptance criterion observable"},
		"no stop record":  {refused(106, "", "", ""), VerificationRefused, "Make each acceptance criterion observable"},
	} {
		journal := &fakeJournal{candidates: []store.StopCandidate{c.in}, live: true}
		writer := &fakeCommenter{id: 7}
		sender := Sender{Journal: journal, Writer: writer, Repository: "o/r", Enabled: func() bool { return true }}
		outcome, err := sender.Step(context.Background())
		if err != nil || outcome != "sent" || writer.calls != 1 || len(journal.recorded) != 1 || journal.recorded[0].Stop != c.stop ||
			journal.recorded[0].Stage != store.StopStageVerification || writer.number != c.in.IssueNumber || !strings.Contains(writer.body, c.want) {
			t.Fatal(name, outcome, err, writer.calls, journal.recorded, writer.body)
		}
		// Posted once for the attempt: the next step finds nothing to send.
		journal.candidates = nil
		if outcome, err := sender.Step(context.Background()); err != nil || outcome != "idle" || writer.calls != 1 {
			t.Fatal(name, "second post", outcome, err, writer.calls)
		}
	}
}

// Issue #1504 (otel-example-quarkus#5): a terminal request for changes,
// whose review repair was spent, is recorded as review-changes-requested at
// the review stage and posted exactly once with its fixed template and the
// lane's flow identity, and nothing else: no reviewer text, no finding line,
// no issue text.
func TestSenderPostsTheReviewChangesRequestedTemplateOnce(t *testing.T) {
	on := func() bool { return true }
	refused := store.StopCandidate{Repository: "o/r", IssueNumber: 5, WorkItem: "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b", Attempt: 2, IntakeGeneration: 4,
		Stage: store.StopStageReview, ReviewReason: "request-changes", StoppedAt: time.Unix(1_800_000_000, 0)}
	journal := &fakeJournal{candidates: []store.StopCandidate{refused}, live: true}
	writer := &fakeCommenter{id: 41}
	outcome, err := Sender{Journal: journal, Writer: writer, Repository: "o/r", Enabled: on}.Step(context.Background())
	if err != nil || outcome != "sent" || writer.calls != 1 || journal.finished["sent"] != 41 {
		t.Fatal(outcome, err, writer.calls, journal.finished)
	}
	if len(journal.recorded) != 1 || journal.recorded[0].Stop != ReviewChangesRequested || journal.recorded[0].Stage != store.StopStageReview ||
		journal.recorded[0].Attempt != 2 || journal.recorded[0].IssueNumber != 5 {
		t.Fatal("recorded", journal.recorded)
	}
	want, err := Render(journal.recorded[0], nil)
	if err != nil || writer.number != 5 || writer.body != want || !strings.Contains(want, "attempt 2, issue revision 4") {
		t.Fatalf("comment %d %q", writer.number, writer.body)
	}
	// The candidate is journaled now: a second step posts nothing.
	journal.candidates = nil
	if outcome, err := (Sender{Journal: journal, Writer: writer, Repository: "o/r", Enabled: on}).Step(context.Background()); err != nil || outcome != "idle" || writer.calls != 1 {
		t.Fatal("posted twice", outcome, err, writer.calls)
	}
}

// quarkusRecord is the failure record of the observed demo run (issue
// #1552): the repaired candidate's application did not start, so every
// test failed with Quarkus's start-up error.
func quarkusRecord(t *testing.T, mutate func(*failuresummary.Summary)) []byte {
	t.Helper()
	s := failuresummary.Summary{
		FailingTests:   []string{"org.acme.GreetingResourceTest#testHelloEndpoint", "org.acme.TraceResourceTest#testTrace"},
		CompilerErrors: []failuresummary.Location{},
		FailureMessages: []failuresummary.TestFailure{
			{Test: "org.acme.GreetingResourceTest#testHelloEndpoint", Type: "java.lang.RuntimeException", Message: "Failed to start quarkus\nat org.acme.GreetingResourceTest.testHelloEndpoint(GreetingResourceTest.java:14)"},
		},
	}
	if mutate != nil {
		mutate(&s)
	}
	raw, err := json.Marshal(map[string]any{"version": "test", "verificationId": "verification-x", "reason": "candidate-failed", "summary": s})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func refusedRepair(issue int, work string, attempt int) store.StopCandidate {
	return store.StopCandidate{Repository: "o/r", IssueNumber: issue, WorkItem: work, Attempt: attempt, IntakeGeneration: 7,
		Stage: store.StopStageVerification, StopReason: "candidate-captured", VerificationReason: "comparison-failed",
		VerificationDecision: "candidate-failed", StoppedAt: time.Date(2026, 12, 20, 20, 23, 37, 0, time.UTC)}
}

// Issue #1552, repair-refused: the verification repair child's candidate
// was refused again, so the verifier ended the lane at terminal-rejection.
// The stop is posted once as verification-refused with the lane's flow
// identity and the refusal's bounded failure summary, fenced.
func TestSenderPostsARepairRefusedStopWithIdentityAndSummary(t *testing.T) {
	work := "0b5e3c1a-2d4f-4a6b-9c8d-7e6f5a4b3c2d"
	journal := &fakeJournal{candidates: []store.StopCandidate{refusedRepair(12, work, 2)}, live: true, summaries: map[string][]byte{work: quarkusRecord(t, nil)}}
	writer := &fakeCommenter{id: 9}
	sender := Sender{Journal: journal, Writer: writer, Repository: "o/r", Enabled: func() bool { return true }}
	outcome, err := sender.Step(context.Background())
	if err != nil || outcome != "sent" || writer.calls != 1 || writer.number != 12 || len(journal.recorded) != 1 || journal.recorded[0].Stop != VerificationRefused {
		t.Fatal(outcome, err, writer.calls, journal.recorded)
	}
	for _, want := range []string{
		"Stop: `verification-refused`.",
		"Flow: work item `" + work + "`, attempt 2, issue revision 7, stopped at 2026-12-20T20:23:37Z.",
		"it replaces any earlier ai-sdlc stop comment here",
		"```text\nfailing test: org.acme.GreetingResourceTest#testHelloEndpoint\n  java.lang.RuntimeException: Failed to start quarkus\n  at org.acme.GreetingResourceTest.testHelloEndpoint(GreetingResourceTest.java:14)\nfailing test: org.acme.TraceResourceTest#testTrace\n```\n",
		"Apart from the bounded verification summary, it contains no generated content.",
	} {
		if !strings.Contains(writer.body, want) {
			t.Fatalf("missing %q in\n%s", want, writer.body)
		}
	}
	if len(writer.body) > admissionfeedback.MaxBody || strings.Count(writer.body, "```") != 2 {
		t.Fatal("unbounded or unfenced", len(writer.body))
	}
	journal.candidates = nil
	if outcome, err := sender.Step(context.Background()); err != nil || outcome != "idle" || writer.calls != 1 {
		t.Fatal("posted twice", outcome, err, writer.calls)
	}
}

// Issue #1552, terminal-rejection without a summary: a terminal repair
// hand-off whose refusal recorded no failure summary, or whose summary
// cannot be read (a role provisioned before its grant), is still posted,
// with the identity and without a summary section.
func TestSenderPostsATerminalRejectionWithoutASummary(t *testing.T) {
	work := "1c6f4d2b-3e5a-4b7c-8d9e-0f1a2b3c4d5e"
	for name, journal := range map[string]*fakeJournal{
		"no record":   {candidates: []store.StopCandidate{refusedRepair(13, work, 1)}, live: true},
		"read failed": {candidates: []store.StopCandidate{refusedRepair(13, work, 1)}, live: true, summaryErr: errors.New("permission denied")},
		"invalid":     {candidates: []store.StopCandidate{refusedRepair(13, work, 1)}, live: true, summaries: map[string][]byte{work: []byte(`{"summary":{"failingTests":["has space"],"compilerErrors":[]}}`)}},
	} {
		writer := &fakeCommenter{id: 3}
		outcome, err := Sender{Journal: journal, Writer: writer, Repository: "o/r", Enabled: func() bool { return true }}.Step(context.Background())
		if err != nil || outcome != "sent" || writer.calls != 1 || journal.summaryReads != 1 {
			t.Fatal(name, outcome, err, writer.calls, journal.summaryReads)
		}
		if !strings.Contains(writer.body, "attempt 1, issue revision 7") || strings.Contains(writer.body, "```") || strings.Contains(writer.body, "What verification reported") ||
			!strings.Contains(writer.body, "It contains no generated content.") {
			t.Fatal(name, writer.body)
		}
	}
}

// Issue #1552, the observed relabel: the first lane stopped at generation
// and its comment was posted; the relabeled issue's second lane ended at a
// terminal verification refusal. The second lane gets its own comment with
// its current reason and identity, which replaces the stale one for the
// reader; the first lane's comment is never posted again.
func TestSenderPostsTheSecondLaneStopWithItsCurrentReason(t *testing.T) {
	first, second := "2d7a5e3c-4f6b-4c8d-9e0f-1a2b3c4d5e6f", "3e8b6f4d-5a7c-4d9e-8f0a-2b3c4d5e6f7a"
	generation := store.StopCandidate{Repository: "o/r", IssueNumber: 12, WorkItem: first, Attempt: 1, IntakeGeneration: 6,
		Stage: store.StopStageGeneration, StopReason: "uncertain", StoppedAt: time.Date(2026, 12, 20, 19, 40, 0, 0, time.UTC)}
	journal := &fakeJournal{candidates: []store.StopCandidate{generation}, live: true, summaries: map[string][]byte{second: quarkusRecord(t, nil)}}
	writer := &fakeCommenter{id: 1}
	sender := Sender{Journal: journal, Writer: writer, Repository: "o/r", Enabled: func() bool { return true }}
	if outcome, err := sender.Step(context.Background()); err != nil || outcome != "sent" || !strings.Contains(writer.body, "Stop: `generation-stopped`.") {
		t.Fatal(outcome, err, writer.body)
	}
	stale := writer.body
	// The relabel: the first lane's stop is journaled, the second lane's
	// terminal refusal is the only new candidate.
	journal.candidates = []store.StopCandidate{refusedRepair(12, second, 2)}
	writer.id = 2
	if outcome, err := sender.Step(context.Background()); err != nil || outcome != "sent" || writer.calls != 2 {
		t.Fatal(outcome, err, writer.calls)
	}
	if writer.body == stale || !strings.Contains(writer.body, "Stop: `verification-refused`.") || !strings.Contains(writer.body, "work item `"+second+"`, attempt 2, issue revision 7") ||
		strings.Contains(writer.body, first) || !strings.Contains(writer.body, "replaces any earlier ai-sdlc stop comment") || !strings.Contains(writer.body, "Failed to start quarkus") {
		t.Fatal(writer.body)
	}
	if len(journal.recorded) != 2 || journal.recorded[1].WorkItem != second || journal.recorded[1].Stop != VerificationRefused {
		t.Fatal(journal.recorded)
	}
	// A generation stop never reads a summary into its comment.
	row := journal.recorded[0]
	if body, err := Render(row, quarkusRecord(t, nil)); err != nil || strings.Contains(body, "```") {
		t.Fatal("summary on a generation stop", body, err)
	}
}

// The summary block is bounded, fenced and validated again at render: a
// credential-shaped entry, a byte outside the charsets or an empty summary
// leaves it out; many entries are cut with a fixed note.
func TestSummaryBlockIsBoundedFencedAndRevalidated(t *testing.T) {
	if SummaryBlock(nil) != "" || SummaryBlock([]byte("not json")) != "" || SummaryBlock([]byte(`{"summary":null}`)) != "" {
		t.Fatal("rendered a missing summary")
	}
	empty, _ := json.Marshal(map[string]any{"summary": failuresummary.Empty()})
	if SummaryBlock(empty) != "" {
		t.Fatal("rendered an empty summary")
	}
	// Built at run time so no scanner sees a token-shaped literal.
	token := "gh" + "p_" + strings.Repeat("Zq8Xv3Lm9T", 4)[:36]
	for name, mutate := range map[string]func(*failuresummary.Summary){
		"credential": func(s *failuresummary.Summary) { s.FailureMessages[0].Message = "token " + token },
		"backtick":   func(s *failuresummary.Summary) { s.FailureMessages[0].Message = "```\n@everyone" },
		"bad name":   func(s *failuresummary.Summary) { s.FailingTests[1] = "<img src=x>" },
		"unsorted": func(s *failuresummary.Summary) {
			s.FailingTests[0], s.FailingTests[1] = s.FailingTests[1], s.FailingTests[0]
		},
		"compiler ws": func(s *failuresummary.Summary) {
			s.CompilerErrors = []failuresummary.Location{{Path: "../etc/passwd", Line: 1}}
		},
	} {
		if block := SummaryBlock(quarkusRecord(t, mutate)); block != "" {
			t.Fatal(name, "rendered", block)
		}
	}
	// Every bound at once: the block stays within MaxSummary and says it
	// was cut.
	full := quarkusRecord(t, func(s *failuresummary.Summary) {
		s.FailingTests, s.FailureMessages = nil, nil
		for i := 0; i < failuresummary.MaxFailingTests; i++ {
			name := "org.acme.T" + strconv.Itoa(i) + "#test"
			s.FailingTests = append(s.FailingTests, name)
			s.FailureMessages = append(s.FailureMessages, failuresummary.TestFailure{Test: name, Message: strings.TrimSpace(strings.Repeat("expected 1 but was 2 ", 8))})
		}
		for i := 1; i <= failuresummary.MaxCompilerErrors; i++ {
			s.CompilerErrors = append(s.CompilerErrors, failuresummary.Location{Path: "src/main/java/A.java", Line: i, Column: 3, Message: "cannot find symbol"})
		}
		s.MissingDependencies = true
	})
	block := SummaryBlock(full)
	if block == "" || len(block) > MaxSummary || !strings.HasSuffix(block, summaryOmitted+"\n```\n") || !strings.HasPrefix(block, "```text\nfailing test: org.acme.T0#test\n") {
		t.Fatalf("%d %q", len(block), block)
	}
	// A summary truncated when it was recorded says so too; compiler
	// errors and the missing-dependency flag render.
	small := quarkusRecord(t, func(s *failuresummary.Summary) {
		s.FailingTests, s.FailureMessages, s.Truncated, s.MissingDependencies = []string{}, nil, true, true
		s.CompilerErrors = []failuresummary.Location{{Path: "src/main/java/A.java", Line: 12, Column: 5, Message: "cannot find symbol"}}
	})
	if got := SummaryBlock(small); got != "```text\ncompiler error: src/main/java/A.java:12:5 cannot find symbol\na dependency was missing from the offline cache\n"+summaryOmitted+"\n```\n" {
		t.Fatalf("%q", got)
	}
	// The longest template with the largest summary fits the comment.
	row := store.StopFeedback{Repository: "o/r", IssueNumber: 1, WorkItem: "4f9c7a5e-6b8d-4e0f-9a1b-3c4d5e6f7a8b", Attempt: 16, IntakeGeneration: 1 << 40,
		Stage: store.StopStageVerification, Stop: ModuleMismatch, StoppedAt: time.Unix(1_800_000_000, 0)}
	body, err := Render(row, full)
	if err != nil || len(body) > admissionfeedback.MaxBody || !strings.Contains(body, block) {
		t.Fatal(len(body), err)
	}
	// A row without a valid identity never renders.
	row.WorkItem = "not-a-uuid"
	if _, err := Render(row, nil); err == nil {
		t.Fatal("rendered without an identity")
	}
}
