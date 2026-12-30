package stopfeedback

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/admissionfeedback"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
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
		"disconnected repository":            {g(1, "repository-disconnected", nil, ""), ""},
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
		// Issue #1650: every review stop without a verdict is
		// review-stopped, a model provider's included; a withdrawn authority
		// is not named.
		"review budget exhausted":         {store.StopCandidate{Stage: store.StopStageReview, Attempt: 1, ReviewReason: "review-budget-exhausted"}, ReviewStopped},
		"review uncertain":                {store.StopCandidate{Stage: store.StopStageReview, Attempt: 1, ReviewReason: "uncertain"}, ReviewStopped},
		"review expired":                  {store.StopCandidate{Stage: store.StopStageReview, Attempt: 1, ReviewReason: "expired"}, ReviewStopped},
		"review provider rate limited":    {store.StopCandidate{Stage: store.StopStageReview, Attempt: 1, ReviewReason: "model-provider-rate-limited"}, ReviewStopped},
		"review provider":                 {store.StopCandidate{Stage: store.StopStageReview, Attempt: 2, ReviewReason: "model-provider"}, ReviewStopped},
		"review request too large":        {store.StopCandidate{Stage: store.StopStageReview, Attempt: 1, ReviewReason: "model-provider-request-too-large"}, ReviewStopped},
		"review model deadline":           {store.StopCandidate{Stage: store.StopStageReview, Attempt: 1, ReviewReason: "model-deadline"}, ReviewStopped},
		"review revoked":                  {store.StopCandidate{Stage: store.StopStageReview, Attempt: 1, ReviewReason: "revoked"}, ""},
		"review rejected":                 {store.StopCandidate{Stage: store.StopStageReview, Attempt: 1, ReviewReason: "rejected"}, ""},
		"review unknown model stop":       {store.StopCandidate{Stage: store.StopStageReview, Attempt: 1, ReviewReason: "model-other"}, ""},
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
	// outcomes maps a work item to its enumerated verification outcome;
	// outcomeErr fails every read; outcomeReads counts them.
	outcomes     map[string]store.StopFeedbackOutcome
	outcomeErr   error
	outcomeReads int
	fakeNotes
}

func (j *fakeJournal) ReadStopFeedbackOutcome(_ context.Context, f store.StopFeedback) (store.StopFeedbackOutcome, error) {
	j.outcomeReads++
	if j.outcomeErr != nil {
		return store.StopFeedbackOutcome{}, j.outcomeErr
	}
	return j.outcomes[f.WorkItem], nil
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

// fakeNotes is the note half of fakeJournal (issue #1744): supersedes are
// the stop comments a later pull request supersedes, recorded by
// RecordStopFeedbackNotes at most once each.
type fakeNotes struct {
	supersedes   []store.StopFeedbackNote
	noted        map[string]bool
	notes        []store.StopFeedbackNote
	noteLive     bool
	noteLiveErr  error
	noteSweepErr error
	noteFinished map[string]int64
	noteReleased int
	noteBegun    int
	// noteFinishLeft is the time the finishing context had left when the
	// outcome was recorded.
	noteFinishLeft time.Duration
}

func (j *fakeJournal) SweepStopFeedbackNotes(context.Context, string) (int64, error) {
	return 0, j.noteSweepErr
}
func (j *fakeJournal) RecordStopFeedbackNotes(context.Context, string) (int64, error) {
	if j.noted == nil {
		j.noted = map[string]bool{}
	}
	var n int64
	for _, note := range j.supersedes {
		if !j.noted[note.Stop.WorkItem] {
			j.noted[note.Stop.WorkItem] = true
			j.notes = append(j.notes, note)
			n++
		}
	}
	return n, nil
}
func (j *fakeJournal) BeginStopFeedbackNote(context.Context, string) (store.StopFeedbackNote, bool, error) {
	if len(j.notes) == 0 {
		return store.StopFeedbackNote{}, false, nil
	}
	n := j.notes[0]
	j.notes = j.notes[1:]
	j.noteBegun++
	return n, true, nil
}
func (j *fakeJournal) StopFeedbackNoteLive(context.Context, store.StopFeedbackNote) (bool, error) {
	if j.noteLiveErr != nil {
		return false, j.noteLiveErr
	}
	return j.noteLive, nil
}
func (j *fakeJournal) ReleaseStopFeedbackNote(_ context.Context, n store.StopFeedbackNote) error {
	j.noteReleased++
	j.notes = append(j.notes, n)
	return nil
}
func (j *fakeJournal) FinishStopFeedbackNote(ctx context.Context, _ store.StopFeedbackNote, state string, id int64) error {
	if deadline, ok := ctx.Deadline(); ok {
		j.noteFinishLeft = time.Until(deadline)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if j.noteFinished == nil {
		j.noteFinished = map[string]int64{}
	}
	j.noteFinished[state] = id
	return nil
}

type fakeCommenter struct {
	delay  time.Duration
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
	time.Sleep(c.delay)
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
	want, err := Render(journal.recorded[0], store.StopFeedbackOutcome{})
	if err != nil || writer.number != 5 || writer.body != want || !strings.Contains(want, "attempt 2, issue revision 4") {
		t.Fatalf("comment %d %q", writer.number, writer.body)
	}
	// The candidate is journaled now: a second step posts nothing.
	journal.candidates = nil
	if outcome, err := (Sender{Journal: journal, Writer: writer, Repository: "o/r", Enabled: on}).Step(context.Background()); err != nil || outcome != "idle" || writer.calls != 1 {
		t.Fatal("posted twice", outcome, err, writer.calls)
	}
}

func refusedRepair(issue int, work string, attempt int) store.StopCandidate {
	return store.StopCandidate{Repository: "o/r", IssueNumber: issue, WorkItem: work, Attempt: attempt, IntakeGeneration: 7,
		Stage: store.StopStageVerification, StopReason: "candidate-captured", VerificationReason: "comparison-failed",
		VerificationDecision: "candidate-failed", StoppedAt: time.Date(2026, 12, 20, 20, 23, 37, 0, time.UTC)}
}

var terminalRejection = store.StopFeedbackOutcome{Decision: "candidate-failed", Repair: "terminal-rejection"}

// Issue #1552, repair-refused: the verification repair child's candidate
// was refused again, so the verifier ended the lane at terminal-rejection.
// The stop is posted once as verification-refused with the lane's flow
// identity and its enumerated outcome.
func TestSenderPostsARepairRefusedStopWithIdentityAndOutcome(t *testing.T) {
	work := "0b5e3c1a-2d4f-4a6b-9c8d-7e6f5a4b3c2d"
	journal := &fakeJournal{candidates: []store.StopCandidate{refusedRepair(12, work, 2)}, live: true, outcomes: map[string]store.StopFeedbackOutcome{work: terminalRejection}}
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
		"Outcome: verification decision `candidate-failed`; repair `terminal-rejection` (the repaired change was also refused, so the repair budget is spent).",
		"It contains no generated content.",
	} {
		if !strings.Contains(writer.body, want) {
			t.Fatalf("missing %q in\n%s", want, writer.body)
		}
	}
	if len(writer.body) > admissionfeedback.MaxBody || strings.Contains(writer.body, "```") {
		t.Fatal("unbounded or carries a block", len(writer.body))
	}
	journal.candidates = nil
	if outcome, err := sender.Step(context.Background()); err != nil || outcome != "idle" || writer.calls != 1 {
		t.Fatal("posted twice", outcome, err, writer.calls)
	}
}

// Issue #1552, terminal-rejection and the other terminal hand-off outcomes
// on an original attempt are named in fixed words; an unknown value, a
// forwarded hand-off or a failed read leaves the outcome out, and the
// comment is still sent.
func TestSenderPostsATerminalRejectionOutcomeFromClosedSetsOnly(t *testing.T) {
	work := "1c6f4d2b-3e5a-4b7c-8d9e-0f1a2b3c4d5e"
	for name, c := range map[string]struct {
		outcome store.StopFeedbackOutcome
		err     error
		want    string
	}{
		"terminal-rejection": {terminalRejection, nil, "repair `terminal-rejection` (the repaired change was also refused, so the repair budget is spent)"},
		"not-authorized":     {store.StopFeedbackOutcome{Decision: "regression", Repair: "not-authorized"}, nil, "Outcome: verification decision `regression`; repair `not-authorized` (verification repair is not enabled for this installation)."},
		"exhausted":          {store.StopFeedbackOutcome{Repair: "exhausted"}, nil, "Outcome: repair `exhausted` (the repair budget was used up)."},
		"no-test-report":     {store.StopFeedbackOutcome{Decision: "candidate-failed", Repair: "no-test-report"}, nil, "repair `no-test-report`"},
		"infrastructure":     {store.StopFeedbackOutcome{Decision: "verification-timeout"}, nil, "Outcome: verification decision `verification-timeout`."},
		"forwarded":          {store.StopFeedbackOutcome{Repair: "forwarded"}, nil, ""},
		"unknown":            {store.StopFeedbackOutcome{Decision: "Failed to start quarkus", Repair: "<b>x</b>"}, nil, ""},
		"read failed":        {terminalRejection, errors.New("permission denied"), ""},
	} {
		journal := &fakeJournal{candidates: []store.StopCandidate{refusedRepair(13, work, 1)}, live: true, outcomes: map[string]store.StopFeedbackOutcome{work: c.outcome}, outcomeErr: c.err}
		writer := &fakeCommenter{id: 3}
		outcome, err := Sender{Journal: journal, Writer: writer, Repository: "o/r", Enabled: func() bool { return true }}.Step(context.Background())
		if err != nil || outcome != "sent" || writer.calls != 1 || journal.outcomeReads != 1 || !strings.Contains(writer.body, "attempt 1, issue revision 7") {
			t.Fatal(name, outcome, err, writer.calls, journal.outcomeReads, writer.body)
		}
		if c.want == "" {
			if strings.Contains(writer.body, "Outcome:") || strings.Contains(writer.body, "quarkus") || strings.Contains(writer.body, "<b>") {
				t.Fatal(name, writer.body)
			}
		} else if !strings.Contains(writer.body, c.want) {
			t.Fatalf("%s: missing %q in\n%s", name, c.want, writer.body)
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
	journal := &fakeJournal{candidates: []store.StopCandidate{generation}, live: true, outcomes: map[string]store.StopFeedbackOutcome{second: terminalRejection, first: terminalRejection}}
	writer := &fakeCommenter{id: 1}
	sender := Sender{Journal: journal, Writer: writer, Repository: "o/r", Enabled: func() bool { return true }}
	if outcome, err := sender.Step(context.Background()); err != nil || outcome != "sent" || !strings.Contains(writer.body, "Stop: `generation-stopped`.") {
		t.Fatal(outcome, err, writer.body)
	}
	// A generation stop never names a verification outcome.
	if strings.Contains(writer.body, "Outcome:") {
		t.Fatal("outcome on a generation stop", writer.body)
	}
	stale := writer.body
	journal.candidates = []store.StopCandidate{refusedRepair(12, second, 2)}
	writer.id = 2
	if outcome, err := sender.Step(context.Background()); err != nil || outcome != "sent" || writer.calls != 2 {
		t.Fatal(outcome, err, writer.calls)
	}
	if writer.body == stale || !strings.Contains(writer.body, "Stop: `verification-refused`.") || !strings.Contains(writer.body, "work item `"+second+"`, attempt 2, issue revision 7") ||
		strings.Contains(writer.body, first) || !strings.Contains(writer.body, "replaces any earlier ai-sdlc stop comment") || !strings.Contains(writer.body, "repair `terminal-rejection`") {
		t.Fatal(writer.body)
	}
	if len(journal.recorded) != 2 || journal.recorded[1].WorkItem != second || journal.recorded[1].Stop != VerificationRefused {
		t.Fatal(journal.recorded)
	}
}

// Audit of #1555: the complete posted body of a terminal verification stop
// carries the identity and the enumerated outcome only. Whatever private
// data the attempt's failure carried (an email, a customer name, a path, a
// fixture value, a test name or message) never reaches it, even when a
// journal value tries to smuggle it.
func TestSenderBodyExcludesPrivateFailureData(t *testing.T) {
	work := "4f9c7a5e-6b8d-4e0f-9a1b-3c4d5e6f7a8b"
	private := []string{"alice@example.invalid", "Acme Customer Ltd", "src/test/resources/fixtures/customers.json", "fixture-value-7731",
		"org.acme.GreetingResourceTest#testHelloEndpoint", "Failed to start quarkus"}
	smuggled := store.StopFeedbackOutcome{Decision: "expected customer " + private[0], Repair: private[3]}
	for name, o := range map[string]store.StopFeedbackOutcome{"enumerated": terminalRejection, "smuggled": smuggled} {
		journal := &fakeJournal{candidates: []store.StopCandidate{refusedRepair(21, work, 2)}, live: true, outcomes: map[string]store.StopFeedbackOutcome{work: o}}
		writer := &fakeCommenter{id: 5}
		if outcome, err := (Sender{Journal: journal, Writer: writer, Repository: "o/r", Enabled: func() bool { return true }}).Step(context.Background()); err != nil || outcome != "sent" {
			t.Fatal(name, outcome, err)
		}
		for _, p := range private {
			if strings.Contains(writer.body, p) {
				t.Fatalf("%s: posted %q in\n%s", name, p, writer.body)
			}
		}
		if !strings.Contains(writer.body, "Flow: work item `"+work+"`, attempt 2, issue revision 7, stopped at 2026-12-20T20:23:37Z.") ||
			!strings.Contains(writer.body, "replaces any earlier ai-sdlc stop comment") {
			t.Fatal(name, "identity missing", writer.body)
		}
	}
	// A row without a valid identity never renders.
	row := store.StopFeedback{Repository: "o/r", IssueNumber: 1, WorkItem: "not-a-uuid", Attempt: 1, IntakeGeneration: 1,
		Stage: store.StopStageVerification, Stop: VerificationRefused, StoppedAt: time.Unix(1_800_000_000, 0)}
	if _, err := Render(row, store.StopFeedbackOutcome{}); err == nil {
		t.Fatal("rendered without an identity")
	}
	// Every template with the longest outcome fits the comment.
	row.WorkItem, row.Attempt, row.IntakeGeneration = work, 16, 1<<40
	for stop := range templates {
		row.Stop, row.Stage = stop, Stage(stop)
		if body, err := Render(row, store.StopFeedbackOutcome{Decision: "candidate-dependencies-unavailable", Repair: "no-test-report"}); err != nil || len(body) > admissionfeedback.MaxBody {
			t.Fatal(stop, len(body), err)
		}
	}
}

// Issue #1634: a generation stopped after a model call failed at the model
// provider names the provider as the cause, in fixed words, from the model
// call stop recorded with the model-failure exit. A rate limit is named
// apart; a stop that is not the provider's (deadline), an unknown value or a
// failed read leaves the cause out, and the comment is still sent.
func TestSenderNamesTheModelProviderAsAGenerationStopsCause(t *testing.T) {
	work := "2d7e5f3c-4a6b-4c8d-9e0f-1a2b3c4d5e6f"
	stopped := store.StopCandidate{Repository: "o/r", IssueNumber: 31, WorkItem: work, Attempt: 1, IntakeGeneration: 4,
		Stage: store.StopStageGeneration, StopReason: "uncertain", ExitCode: code(candidate.ModelFailureExitCode), StoppedAt: time.Unix(1_800_000_000, 0)}
	for name, c := range map[string]struct {
		outcome store.StopFeedbackOutcome
		readErr error
		want    string
	}{
		"rate-limited": {outcome: store.StopFeedbackOutcome{ModelStop: "provider-rate-limited"}, want: "Cause: the model provider rate-limited this attempt's model calls (HTTP 429) until the model gateway's retries or the call's time ran out"},
		"provider":     {outcome: store.StopFeedbackOutcome{ModelStop: "provider"}, want: "Cause: a model call to the model provider failed or did not answer in time (`model-provider`)."},
		"too-large":    {outcome: store.StopFeedbackOutcome{ModelStop: "provider-request-too-large"}, want: "`model-provider-request-too-large`"},
		// Issue #1747: a call the provider never saw is not blamed on it.
		"gateway": {outcome: store.StopFeedbackOutcome{ModelStop: "gateway"}, want: "Cause: a model call did not reach the model provider: the installation's model gateway refused it before forwarding it, or could not be reached (`model-gateway`)."},
		// Issue #1846: an answer cut at the token limit with no retry available.
		"answer-truncated": {outcome: store.StopFeedbackOutcome{ModelStop: "answer-truncated"}, want: "no further retry was available: the attempt's bounded retries were spent or could not be confirmed (`model-answer-truncated`)."},
		"deadline":         {outcome: store.StopFeedbackOutcome{ModelStop: "deadline"}},
		"unknown":          {outcome: store.StopFeedbackOutcome{ModelStop: "provider-exploded"}},
		"none":             {},
		"read-failure":     {outcome: store.StopFeedbackOutcome{ModelStop: "provider-rate-limited"}, readErr: errors.New("denied")},
	} {
		t.Run(name, func(t *testing.T) {
			journal := &fakeJournal{candidates: []store.StopCandidate{stopped}, live: true, outcomes: map[string]store.StopFeedbackOutcome{work: c.outcome}, outcomeErr: c.readErr}
			writer := &fakeCommenter{id: 5}
			sender := Sender{Journal: journal, Writer: writer, Repository: "o/r", Enabled: func() bool { return true }}
			outcome, err := sender.Step(context.Background())
			if err != nil || outcome != "sent" || writer.calls != 1 || journal.recorded[0].Stop != GenerationStopped {
				t.Fatal(outcome, err, writer.calls, journal.recorded)
			}
			if !strings.Contains(writer.body, "Stop: `generation-stopped`.") {
				t.Fatal(writer.body)
			}
			if c.want == "" {
				if strings.Contains(writer.body, "Cause:") {
					t.Fatalf("cause named for %s:\n%s", name, writer.body)
				}
				return
			}
			if !strings.Contains(writer.body, c.want) || len(writer.body) > admissionfeedback.MaxBody {
				t.Fatalf("missing %q in\n%s", c.want, writer.body)
			}
		})
	}
	// Only the generation-stopped template carries the cause.
	row := store.StopFeedback{Repository: "o/r", IssueNumber: 31, WorkItem: work, Attempt: 1, IntakeGeneration: 4, Stage: store.StopStageGeneration,
		Stop: GenerationNoChange, StoppedAt: time.Unix(1_800_000_000, 0)}
	body, err := Render(row, store.StopFeedbackOutcome{ModelStop: "provider-rate-limited"})
	if err != nil || strings.Contains(body, "Cause:") {
		t.Fatal(err, body)
	}
	for _, stop := range store.ModelStops {
		if line := ModelStopLine(stop); (line == "") != (stop == "deadline") {
			t.Fatal("model stop cause", stop, line)
		}
	}
}

// Issue #1650: an independent review that stopped without a verdict posts
// the review-stopped comment, so the issue's current stop is no longer an
// earlier lane's generation stop. When its model provider caused the stop
// (the review's reason names a model call stop, migration 0093), the comment
// names the provider as the cause in the same fixed words as a generation
// stop; any other review stop, or a failed read, leaves the cause out.
func TestSenderPostsAReviewStopNamingTheModelProvider(t *testing.T) {
	work := "3e8f6a4d-5b7c-4d9e-8f1a-2b3c4d5e6f70"
	stopped := store.StopCandidate{Repository: "o/r", IssueNumber: 32, WorkItem: work, Attempt: 2, IntakeGeneration: 5,
		Stage: store.StopStageReview, ReviewReason: "model-provider-rate-limited", StoppedAt: time.Unix(1_800_000_000, 0)}
	for name, c := range map[string]struct {
		reason  string
		outcome store.StopFeedbackOutcome
		readErr error
		want    string
	}{
		"rate-limited": {reason: "model-provider-rate-limited", outcome: store.StopFeedbackOutcome{ModelStop: "provider-rate-limited"}, want: "(`model-provider-rate-limited`)"},
		"provider":     {reason: "model-provider", outcome: store.StopFeedbackOutcome{ModelStop: "provider"}, want: "Cause: a model call to the model provider failed or did not answer in time (`model-provider`)."},
		"uncertain":    {reason: "uncertain"},
		"budget":       {reason: "review-budget-exhausted"},
		"read-failure": {reason: "model-provider", outcome: store.StopFeedbackOutcome{ModelStop: "provider"}, readErr: errors.New("denied")},
	} {
		t.Run(name, func(t *testing.T) {
			candidate := stopped
			candidate.ReviewReason = c.reason
			journal := &fakeJournal{candidates: []store.StopCandidate{candidate}, live: true, outcomes: map[string]store.StopFeedbackOutcome{work: c.outcome}, outcomeErr: c.readErr}
			writer := &fakeCommenter{id: 6}
			sender := Sender{Journal: journal, Writer: writer, Repository: "o/r", Enabled: func() bool { return true }}
			outcome, err := sender.Step(context.Background())
			if err != nil || outcome != "sent" || writer.calls != 1 || journal.recorded[0].Stop != ReviewStopped || journal.recorded[0].Stage != store.StopStageReview {
				t.Fatal(outcome, err, writer.calls, journal.recorded)
			}
			if !strings.Contains(writer.body, "Stop: `review-stopped`.") || !strings.Contains(writer.body, "stopped before it reached a verdict") {
				t.Fatal(writer.body)
			}
			if c.want == "" {
				if strings.Contains(writer.body, "Cause:") {
					t.Fatalf("cause named for %s:\n%s", name, writer.body)
				}
				return
			}
			if !strings.Contains(writer.body, c.want) || len(writer.body) > admissionfeedback.MaxBody {
				t.Fatalf("missing %q in\n%s", c.want, writer.body)
			}
		})
	}
	// The other review stops never carry a model cause.
	row := store.StopFeedback{Repository: "o/r", IssueNumber: 32, WorkItem: work, Attempt: 2, IntakeGeneration: 5, Stage: store.StopStageReview,
		Stop: CriterionConflict, StoppedAt: time.Unix(1_800_000_000, 0)}
	body, err := Render(row, store.StopFeedbackOutcome{ModelStop: "provider-rate-limited"})
	if err != nil || strings.Contains(body, "Cause:") {
		t.Fatal(err, body)
	}
	if Stage(ReviewStopped) != store.StopStageReview {
		t.Fatal("review-stopped stage")
	}
}

func supersede(item string, pull int) store.StopFeedbackNote {
	return store.StopFeedbackNote{PullRequest: pull, Stop: store.StopFeedback{Repository: "o/r", IssueNumber: 87, WorkItem: item, Attempt: 1, IntakeGeneration: 3,
		Stage: store.StopStageGeneration, Stop: GenerationNoChange, StoppedAt: time.Unix(1_800_000_000, 0)}}
}

// Issue #1744: with no stop comment to send, a step posts the one note that
// supersedes a stop comment a later pull request replaced, naming the pull
// request and the stop, with no generated content; a second step posts
// nothing. A pending stop comment is always sent first.
func TestSenderPostsTheSupersedingNoteOnce(t *testing.T) {
	on := func() bool { return true }
	item := "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b"
	journal := &fakeJournal{candidates: []store.StopCandidate{noChange()}, live: true}
	journal.supersedes, journal.noteLive = []store.StopFeedbackNote{supersede(item, 127)}, true
	writer := &fakeCommenter{id: 41}
	sender := Sender{Journal: journal, Writer: writer, Repository: "o/r", Enabled: on}
	if outcome, err := sender.Step(context.Background()); err != nil || outcome != "sent" || journal.noteBegun != 0 {
		t.Fatal("stop comment first", outcome, err, journal.noteBegun)
	}
	journal.candidates = nil
	writer.id = 42
	if outcome, err := sender.Step(context.Background()); err != nil || outcome != "note-sent" || writer.calls != 2 || journal.noteFinished["sent"] != 42 {
		t.Fatal("note", outcome, err, writer.calls, journal.noteFinished)
	}
	body := writer.body
	for _, want := range []string{Marker + "\n", "pull request #127.", "`" + GenerationNoChange + "`", "`" + item + "`", "attempt 1", "2027-01-15T08:00:00Z",
		NoteDocsURL, "no generated content"} {
		if !strings.Contains(body, want) || writer.number != 87 {
			t.Fatalf("note lacks %q:\n%s", want, body)
		}
	}
	if !strings.HasPrefix(body, Marker+"\n") || len(body) > admissionfeedback.MaxBody {
		t.Fatal("note shape", body)
	}
	if outcome, err := sender.Step(context.Background()); err != nil || outcome != "idle" || writer.calls != 2 {
		t.Fatal("note sent twice", outcome, err, writer.calls)
	}
}

// A note's outcomes follow the stop comment's: a stale fence or a disabled
// option supersedes it before any forge call, a forge failure is uncertain,
// a fence read failure returns it to pending, and a journal failure fails
// the step before any forge call. A note that does not render is superseded
// unsent.
func TestSenderNoteOutcomes(t *testing.T) {
	on := func() bool { return true }
	item := "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b"
	cases := map[string]struct {
		live    bool
		liveErr error
		err     error
		note    store.StopFeedbackNote
		outcome string
		state   string
		calls   int
		fails   bool
	}{
		"stale":         {live: false, note: supersede(item, 9), outcome: "note-superseded", state: "superseded"},
		"forge failure": {live: true, err: admissionfeedback.ErrForge, note: supersede(item, 9), outcome: "note-uncertain", state: "uncertain", calls: 1},
		"refused":       {live: true, err: admissionfeedback.ErrNotSent, note: supersede(item, 9), outcome: "note-superseded", state: "superseded", calls: 1},
		"fence read":    {live: true, liveErr: errors.New("reset"), note: supersede(item, 9), fails: true},
		"no number":     {live: true, note: supersede(item, 0), outcome: "note-superseded", state: "superseded"},
		"bad item":      {live: true, note: supersede("not-a-uuid", 9), outcome: "note-superseded", state: "superseded"},
	}
	for name, c := range cases {
		journal := &fakeJournal{}
		journal.supersedes, journal.noteLive, journal.noteLiveErr = []store.StopFeedbackNote{c.note}, c.live, c.liveErr
		writer := &fakeCommenter{id: 5, err: c.err}
		outcome, err := Sender{Journal: journal, Writer: writer, Repository: "o/r", Enabled: on}.Step(context.Background())
		if c.fails {
			if err == nil || outcome != "" || writer.calls != 0 || len(journal.noteFinished) != 0 || journal.noteReleased != 1 {
				t.Fatal(name, outcome, err, writer.calls, journal.noteFinished, journal.noteReleased)
			}
			continue
		}
		if _, ok := journal.noteFinished[c.state]; err != nil || outcome != c.outcome || writer.calls != c.calls || !ok || len(journal.noteFinished) != 1 {
			t.Fatal(name, outcome, err, writer.calls, journal.noteFinished)
		}
	}
	// The option is re-read by the fence.
	calls := 0
	journal := &fakeJournal{}
	journal.supersedes, journal.noteLive = []store.StopFeedbackNote{supersede(item, 9)}, true
	writer := &fakeCommenter{id: 5}
	if outcome, err := (Sender{Journal: journal, Writer: writer, Repository: "o/r", Enabled: func() bool { calls++; return calls == 1 }}).Step(context.Background()); err != nil || outcome != "note-superseded" || writer.calls != 0 {
		t.Fatal("disabled fence", outcome, err, writer.calls)
	}
	// A failed note sweep fails the step before any forge call.
	journal = &fakeJournal{}
	journal.supersedes, journal.noteLive, journal.noteSweepErr = []store.StopFeedbackNote{supersede(item, 9)}, true, errors.New("x")
	if _, err := (Sender{Journal: journal, Writer: writer, Repository: "o/r", Enabled: on}).Step(context.Background()); err == nil || writer.calls != 0 || journal.noteBegun != 0 {
		t.Fatal("note sweep failure ignored", err)
	}
}

// RenderNote refuses a row the stop feedback would not render, and its body
// carries only journal values: no stop reason text or failure data.
func TestRenderNoteRefusesUnrenderableRows(t *testing.T) {
	ok := supersede("8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b", 3)
	if _, err := RenderNote(ok); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*store.StopFeedbackNote){
		"unknown stop":  func(n *store.StopFeedbackNote) { n.Stop.Stop = "retired-stop" },
		"wrong stage":   func(n *store.StopFeedbackNote) { n.Stop.Stage = store.StopStageVerification },
		"zero pull":     func(n *store.StopFeedbackNote) { n.PullRequest = 0 },
		"huge pull":     func(n *store.StopFeedbackNote) { n.PullRequest = 2147483648 },
		"attempt 0":     func(n *store.StopFeedbackNote) { n.Stop.Attempt = 0 },
		"attempt 17":    func(n *store.StopFeedbackNote) { n.Stop.Attempt = 17 },
		"no stop time":  func(n *store.StopFeedbackNote) { n.Stop.StoppedAt = time.Time{} },
		"markdown item": func(n *store.StopFeedbackNote) { n.Stop.WorkItem = "`x`" },
	} {
		n := ok
		mutate(&n)
		if body, err := RenderNote(n); err == nil {
			t.Fatal(name, body)
		}
	}
	if _, err := RenderNote(func() store.StopFeedbackNote { n := ok; n.PullRequest = 2147483647; n.Stop.Attempt = 16; return n }()); err != nil {
		t.Fatal("bounds", err)
	}
}

// A note's outcome is recorded with its own bound that starts after the
// forge call: a post slower than part of that bound is still recorded sent
// with its comment ID, and the bound is whole when the outcome is written
// (CodeRabbit on #1751).
func TestSenderRecordsASlowNotePostWithAFreshBound(t *testing.T) {
	journal := &fakeJournal{}
	journal.supersedes, journal.noteLive = []store.StopFeedbackNote{supersede("8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b", 9)}, true
	writer := &fakeCommenter{id: 77, delay: 1500 * time.Millisecond}
	outcome, err := Sender{Journal: journal, Writer: writer, Repository: "o/r", Enabled: func() bool { return true }}.Step(context.Background())
	if err != nil || outcome != "note-sent" || journal.noteFinished["sent"] != 77 {
		t.Fatal(outcome, err, journal.noteFinished)
	}
	if journal.noteFinishLeft < 4500*time.Millisecond {
		t.Fatal("finishing bound started before the forge call", journal.noteFinishLeft)
	}
}
