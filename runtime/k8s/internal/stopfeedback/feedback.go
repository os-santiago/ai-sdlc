// Package stopfeedback turns a lane that stopped terminally at generation or
// verification, or at review on a criterion conflict or a request for
// changes no repair can follow, into one bounded issue comment that tells
// the issue author,
// in plain words, where the work stopped and what to do next (issue #1327).
//
// The comment is built from a fixed template selected by a closed stop name,
// the flow identity of the stopped lane (its work item, attempt, issue
// revision and stop time, all journal values) and, for a refused
// verification, the refusal's bounded failure summary (issue #1552):
// failing test names with their bounded failure messages, compiler error
// locations with their bounded messages and the missing-dependency flag
// (internal/failuresummary). The summary is validated again here (charsets,
// bounds, no credential-shaped entry), cut to MaxSummary bytes and rendered
// only inside a fenced block as untrusted data; a summary that does not
// validate is left out. The comment never contains issue text, model or
// generator output, SCC output, raw test reports or any other content of the
// attempt.
package stopfeedback

import (
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/admissionfeedback"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/failuresummary"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repair"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// The closed set of stops a comment can name. GenerationNoChange and
// RepairNoChange are the flow console's diagnostics of the same stops.
const (
	GenerationNoChange  = candidate.GenerationNoChangeStage
	RepairNoChange      = repair.NoChangeStage
	GenerationStopped   = "generation-stopped"
	VerificationRefused = "verification-refused"
	VerificationStopped = "verification-stopped"
	// CriterionConflict is the review stop of issue #1022: the independent
	// review judged the acceptance criteria contradictory or unsatisfiable
	// under the project's verification (store.ReviewCriterionConflict).
	CriterionConflict = store.ReviewCriterionConflict
	// ReviewChangesRequested is the review stop of issue #1504: the
	// independent review requested changes and no review repair can follow
	// (the repair was already spent, or its window closed).
	ReviewChangesRequested = store.ReviewChangesRequestedStop
	// AlreadySatisfiedUnconfirmed is the verification-refused stop of issue
	// #1371: a "no-failing-test" refusal whose stop record names new-test
	// evidence and a review that did not confirm it (disagreed, uncertain or
	// not asked). The candidate's new tests for the criteria already passed
	// on the base code; since issue #1337 such a decision is never recorded
	// as resolved without the reviewer's confirmation.
	AlreadySatisfiedUnconfirmed = "already-satisfied-unconfirmed"
	// AlreadySatisfiedUnconfirmedModified is the same stop when the stop
	// record names modified-file evidence instead (issue #1374): the
	// candidate only updated existing test files, so the comment's wording
	// does not say tests were written for the criteria.
	AlreadySatisfiedUnconfirmedModified = "already-satisfied-unconfirmed-modified"
	// ModuleMismatch is the verification-refused stop of issue #1353: the
	// refused verification's stop record names the module-mismatch
	// decision. The proposed change touched only modules other than the
	// one the issue declares (project.ModuleMismatch).
	ModuleMismatch = project.ModuleMismatch
)

// ErrFeedback is the single error of rendering.
var ErrFeedback = errors.New("stop feedback denied")

// Marker opens every stop comment so people and tools can recognize it. It
// carries no data.
const Marker = "<!-- ai-sdlc:stop-feedback v1 -->"

// DocsURL is the public description of the stops and of the issue format.
const DocsURL = "https://github.com/os-santiago/ai-sdlc/blob/main/docs/operations/admission-feedback.md#stop-feedback"

type template struct{ stage, what, next string }

var templates = map[string]template{
	GenerationNoChange: {store.StopStageGeneration,
		"The generator finished without proposing a change: it read this issue and the repository and found nothing it could change to meet the acceptance criteria.",
		"Make the acceptance criteria concrete and observable: name the behavior, endpoint, field or file that must change and the result a test can check. If the change already exists, say so or close the issue."},
	RepairNoChange: {store.StopStageGeneration,
		"The proposed change was sent back for repair, and the single repair attempt finished without changing it.",
		"Check that the acceptance criteria can be demonstrated by a test that fails before the change and passes after it, that they do not conflict with the existing tests, and that they do not leave room for the change to be read differently."},
	GenerationStopped: {store.StopStageGeneration,
		"The generation attempt stopped before it produced a change that could be verified, for example on its time or step budget or an infrastructure stop.",
		"If the issue asks for a large change, split it into smaller issues. Otherwise retry; if it stops again, ask the installation's operator to look at the flow console."},
	VerificationRefused: {store.StopStageVerification,
		"Independent verification refused the proposed change: its tests did not demonstrate the acceptance criteria, or the change failed the repository's tests, and no repair is left.",
		"Make each acceptance criterion observable by a test (an input and the expected result), and keep the request within what one change can demonstrate."},
	AlreadySatisfiedUnconfirmed: {store.StopStageVerification,
		"Tests written for these acceptance criteria already pass on the current code, so the requirement may already be met. The independent check did not confirm it, so the issue was not treated as done, and no repair is left.",
		"If the behavior already works, close the issue. If something is still missing, add an acceptance criterion that fails today: an input and the expected result that the current code gets wrong."},
	AlreadySatisfiedUnconfirmedModified: {store.StopStageVerification,
		"Existing tests updated for these acceptance criteria already pass on the current code, so the requirement may already be met. The independent check did not confirm it, so the issue was not treated as done, and no repair is left.",
		"If the behavior already works, close the issue. If something is still missing, add an acceptance criterion that fails today: an input and the expected result that the current code gets wrong."},
	ModuleMismatch: {store.StopStageVerification,
		"The proposed change did not touch the module this issue declares: every file it changed is in another module, and no repair is left.",
		"Check that the declared module (the title scope, the Module line or the module field) is the one that must change. If it is, name in the acceptance criteria the behavior that module must show; if the change belongs elsewhere, declare that module instead."},
	VerificationStopped: {store.StopStageVerification,
		"Verification could not finish, for an infrastructure reason (for example a time-out, memory, a dependency that was not available, or an authority that changed before it started).",
		"No change to the issue is needed. Retry later; if it stops again, ask the installation's operator to look at the flow console."},
	CriterionConflict: {store.StopStageReview,
		"The independent review found that the acceptance criteria cannot all be met as written: two of them contradict each other, or one asks for something the project's verification cannot show, such as a test level it never runs or one that cannot observe the behavior. No repair was attempted, because no change could satisfy them.",
		"Reconcile the acceptance criteria: remove or reword the conflicting ones so that each can be shown by a test the project's verification runs. Ask for a behavior and its observable result rather than a specific test level, unless that level matters."},
	ReviewChangesRequested: {store.StopStageReview,
		"The independent review found the proposed change incomplete or incorrect against the acceptance criteria, and no repair is left: the one repair attempt was already used, or its time ran out.",
		"Make the acceptance criteria cover the edge cases and error paths the change must handle, each as an input and the expected result a test can check, and keep the request within what one change can demonstrate. The installation's operator can see in the flow console which criteria the review found unmet and what kind of problems it found."},
}

// Stage returns the stage a stop belongs to, or "" for an unknown stop.
func Stage(stop string) string { return templates[stop].stage }

// Classify names a candidate stop (store.StopFeedbackCandidates) from its
// enumerated journal values only, or returns "" when it cannot. A generation
// that exited with SCC's no-change code is generation-no-change for an
// initial generation (attempt 1, no repair parent) and repair-no-change for a
// verification repair, as is a repair whose net tree was unchanged; every
// other generation stop is generation-stopped (including a review repair
// that exited 10). A verification refused on its comparison is
// already-satisfied-unconfirmed when its stop record names the
// "no-failing-test" decision with new-test evidence and a review outcome
// other than confirmed, already-satisfied-unconfirmed-modified when it
// names modified-file evidence instead (issue #1374: the same refusal, with
// the wording for updated existing tests) — both come from
// unconfirmedAlreadySatisfied in verificationflow — module-mismatch when
// its stop record names the
// module-mismatch decision (issue #1353), and verification-refused
// otherwise, also when it has no stop record or one without that detail; any other failed verification is
// verification-stopped: uncertain, expired, and rejected, which only a
// queued verification whose authority proof no longer holds records
// (verificationflow's RejectQueuedVerification), never failing tests. A
// review stopped on a criterion conflict is criterion-conflict, and one
// stopped on a request for changes (which StopFeedbackCandidates returns
// only once no repair can follow it) is review-changes-requested; no other
// review stop is named.
func Classify(c store.StopCandidate) string {
	switch c.Stage {
	case store.StopStageGeneration:
		if c.StopReason == "" || c.StopReason == "candidate-captured" || c.StopReason == "authority-revoked" {
			return ""
		}
		noChange := c.ExitCode != nil && *c.ExitCode == candidate.NoChangeExitCode
		switch {
		case c.StopReason == "capture-"+candidate.RefusalRepairUnchangedTree:
			return RepairNoChange
		case noChange && c.RepairKind == "verification":
			return RepairNoChange
		case noChange && c.RepairKind == "" && c.Attempt == 1:
			return GenerationNoChange
		}
		return GenerationStopped
	case store.StopStageVerification:
		switch c.VerificationReason {
		case "comparison-failed":
			if stop := alreadySatisfiedUnconfirmed(c); stop != "" {
				return stop
			}
			if c.VerificationDecision == project.ModuleMismatch {
				return ModuleMismatch
			}
			return VerificationRefused
		case "uncertain", "expired", "rejected":
			return VerificationStopped
		}
	case store.StopStageReview:
		switch c.ReviewReason {
		case store.ReviewCriterionConflict:
			return CriterionConflict
		case "request-changes":
			return ReviewChangesRequested
		}
	}
	return ""
}

// alreadySatisfiedUnconfirmed names the stop of a refused verification
// whose stop record names an already-satisfied decision the reviewer did
// not confirm — the "no-failing-test" decision, an evidence kind and a
// review outcome from the store's closed sets, other than confirmed — or ""
// when it does not. The evidence kind selects the stop: new-test evidence
// is AlreadySatisfiedUnconfirmed, modified-file evidence is
// AlreadySatisfiedUnconfirmedModified (issue #1374).
func alreadySatisfiedUnconfirmed(c store.StopCandidate) string {
	if c.VerificationDecision != "no-failing-test" || c.Review == "confirmed" || !slices.Contains(store.StopVerificationReviews, c.Review) {
		return ""
	}
	switch c.Evidence {
	case "new-tests":
		return AlreadySatisfiedUnconfirmed
	case "modified-files":
		return AlreadySatisfiedUnconfirmedModified
	}
	return ""
}

// Body renders the comment for a stop without a flow identity or a failure
// summary. The output is a pure function of the stop, from a closed set, so
// the same stop always renders the same bytes.
func Body(stop string) (string, error) { return render(stop, "", "") }

// Render renders the comment the sender posts for a journal row: the stop's
// fixed template, the row's flow identity (work item, attempt, issue
// revision and stop time), the statement that it replaces any earlier stop
// comment on the issue (the write fence only lets a current stop through),
// and, for a verification stop, the bounded failure summary of record (the
// verification_failures record StopFeedbackFailureSummary read; nil when
// there is none). A record that does not parse or validate, or a summary
// that would not fit the comment, is left out: the comment is still sent.
// The output is a pure function of its inputs.
func Render(row store.StopFeedback, record []byte) (string, error) {
	identity, ok := flowIdentity(row)
	if !ok {
		return "", ErrFeedback
	}
	summary := ""
	if Stage(row.Stop) == store.StopStageVerification {
		summary = SummaryBlock(record)
	}
	body, err := render(row.Stop, identity, summary)
	if err != nil && summary != "" {
		return render(row.Stop, identity, "")
	}
	return body, err
}

// flowIdentity names the stopped lane from journal values only.
func flowIdentity(row store.StopFeedback) (string, bool) {
	if !workItemPattern(row.WorkItem) || row.Attempt < 1 || row.Attempt > 16 || row.IntakeGeneration < 1 || row.StoppedAt.IsZero() {
		return "", false
	}
	return "Flow: work item `" + row.WorkItem + "`, attempt " + strconv.Itoa(row.Attempt) + ", issue revision " +
		strconv.FormatInt(row.IntakeGeneration, 10) + ", stopped at " + row.StoppedAt.UTC().Truncate(time.Second).Format(time.RFC3339) + ".", true
}

// workItemPattern accepts a lowercase UUID, as the journal stores it.
func workItemPattern(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
				return false
			}
		}
	}
	return true
}

// MaxSummary bounds the rendered failure summary block, fences included.
const MaxSummary = 1600

// summaryOmitted closes a summary block whose entries did not all fit.
const summaryOmitted = "(more entries were omitted)"

// SummaryBlock renders the bounded failure summary of a verification
// failure record as a fenced block, or "" when the record is empty, does not
// parse, or its summary is empty or fails failuresummary.Valid (charsets,
// bounds, a credential-shaped entry). Entries are added in order while the
// block stays within MaxSummary; a summary cut here or when it was recorded
// ends with a fixed note. No entry can close the fence: every charset
// excludes the backtick.
func SummaryBlock(record []byte) string {
	if len(record) == 0 || len(record) > store.MaxVerificationFailureBytes {
		return ""
	}
	var r struct {
		Summary *failuresummary.Summary `json:"summary"`
	}
	if json.Unmarshal(record, &r) != nil || r.Summary == nil || !failuresummary.Valid(*r.Summary) || failuresummary.IsEmpty(*r.Summary) {
		return ""
	}
	sum := *r.Summary
	messages := map[string]failuresummary.TestFailure{}
	for _, m := range sum.FailureMessages {
		messages[m.Test] = m
	}
	var entries []string
	for _, name := range sum.FailingTests {
		entry := "failing test: " + name
		if m, ok := messages[name]; ok {
			first := m.Message
			if m.Type != "" {
				first = m.Type + ": " + first
			}
			entry += "\n  " + strings.ReplaceAll(first, "\n", "\n  ")
		}
		entries = append(entries, entry)
	}
	for _, l := range sum.CompilerErrors {
		entry := "compiler error: " + l.Path + ":" + strconv.Itoa(l.Line)
		if l.Column > 0 {
			entry += ":" + strconv.Itoa(l.Column)
		}
		if l.Message != "" {
			entry += " " + l.Message
		}
		entries = append(entries, entry)
	}
	if sum.MissingDependencies {
		entries = append(entries, "a dependency was missing from the offline cache")
	}
	const open, close = "```text\n", "```\n"
	var b strings.Builder
	b.WriteString(open)
	cut := sum.Truncated
	for _, e := range entries {
		// Room for this entry, its newline, the note and the fence.
		if b.Len()+len(e)+1+len(summaryOmitted)+1+len(close) > MaxSummary {
			cut = true
			break
		}
		b.WriteString(e + "\n")
	}
	if cut {
		b.WriteString(summaryOmitted + "\n")
	}
	b.WriteString(close)
	block := b.String()
	if strings.Count(block, "`") != 6 || b.Len() == len(open)+len(close) {
		return ""
	}
	return block
}

func render(stop, identity, summary string) (string, error) {
	t, ok := templates[stop]
	if !ok {
		return "", ErrFeedback
	}
	var b strings.Builder
	b.WriteString(Marker + "\n")
	b.WriteString("**ai-sdlc stopped work on this issue at " + t.stage + ".**\n\n")
	b.WriteString("Stop: `" + stop + "`. " + t.what + "\n\n")
	if identity != "" {
		b.WriteString(identity + " This is the current stop for this issue: it replaces any earlier ai-sdlc stop comment here.\n\n")
	}
	if summary != "" {
		b.WriteString("What verification reported (a bounded summary of the candidate's test run, shown as untrusted data):\n\n")
		b.WriteString(summary + "\n")
	}
	b.WriteString("What you can do: " + t.next + "\n\n")
	b.WriteString("To try again, edit the issue if needed, then remove the trigger label, wait about 30 seconds and add it again (a maintainer the installation authorizes must apply it). ")
	b.WriteString("The stops are described in " + DocsURL + ".\n\n")
	if summary != "" {
		b.WriteString("<sub>Posted once for this attempt by ai-sdlc stop feedback. Apart from the bounded verification summary, it contains no generated content.</sub>\n")
	} else {
		b.WriteString("<sub>Posted once for this attempt by ai-sdlc stop feedback. It contains no generated content.</sub>\n")
	}
	if b.Len() > admissionfeedback.MaxBody {
		return "", ErrFeedback
	}
	return b.String(), nil
}
