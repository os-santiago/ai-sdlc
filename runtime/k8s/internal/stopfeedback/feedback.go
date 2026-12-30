// Package stopfeedback turns a lane that stopped terminally at generation or
// verification, or at review on a criterion conflict, a request for
// changes no repair can follow or a stop without a verdict, into one
// bounded issue comment that tells
// the issue author,
// in plain words, where the work stopped and what to do next (issue #1327).
//
// The comment is built from a fixed template selected by a closed stop name,
// the flow identity of the stopped lane (its work item, attempt, issue
// revision and stop time, all journal values) and, for a verification stop,
// the verification's enumerated outcome (its decide reason and repair
// hand-off outcome, closed sets checked here; issue #1552). It never
// contains issue text, model or generator output, SCC output, test names,
// test or compiler messages, paths, the failure summary or any other content
// of the attempt: the issue is public, and the failure summary stays
// internal to repair.
package stopfeedback

import (
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/admissionfeedback"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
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
	// ReviewStopped is the review stop of issue #1650: the independent
	// review ended without a verdict (uncertain, expired, at its step budget
	// or at its model provider; store.ReviewStoppedReasons).
	ReviewStopped = store.ReviewStoppedStop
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
		"The independent review found the proposed change incomplete or incorrect against the acceptance criteria, and no repair is left: the repair budget was already used, or its time ran out.",
		"Make the acceptance criteria cover the edge cases and error paths the change must handle, each as an input and the expected result a test can check, and keep the request within what one change can demonstrate. The installation's operator can see in the flow console which criteria the review found unmet and what kind of problems it found."},
	ReviewStopped: {store.StopStageReview,
		"The independent review of the verified change stopped before it reached a verdict, for example on its time or turn budget or an infrastructure stop. The change was neither approved nor rejected.",
		"If the issue asks for a large change, split it into smaller issues. Otherwise retry; if it stops again, ask the installation's operator to look at the flow console."},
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
// only once no repair can follow it) is review-changes-requested; a review
// that stopped without a verdict (store.ReviewStoppedReasons: uncertain,
// expired, review-budget-exhausted or a model call stop, issue #1650) is
// review-stopped; a withdrawn authority (revoked) is not named.
func Classify(c store.StopCandidate) string {
	switch c.Stage {
	case store.StopStageGeneration:
		if c.StopReason == "" || c.StopReason == "candidate-captured" || c.StopReason == "authority-revoked" || c.StopReason == store.RepositoryDisconnectedStop {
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
		if slices.Contains(store.ReviewStoppedReasons, c.ReviewReason) {
			return ReviewStopped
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

// Body renders the comment for a stop without a flow identity or an
// outcome. The output is a pure function of the stop, from a closed set, so
// the same stop always renders the same bytes.
func Body(stop string) (string, error) { return render(stop, "", "") }

// Render renders the comment the sender posts for a journal row: the stop's
// fixed template, the row's flow identity (work item, attempt, issue
// revision and stop time), the statement that it replaces any earlier stop
// comment on the issue (the write fence only lets a current stop through),
// and, for a verification stop, the verification's enumerated outcome. An
// outcome value outside its closed set is left out. The output is a pure
// function of its inputs.
func Render(row store.StopFeedback, outcome store.StopFeedbackOutcome) (string, error) {
	identity, ok := flowIdentity(row)
	if !ok {
		return "", ErrFeedback
	}
	line := ""
	switch {
	case Stage(row.Stop) == store.StopStageVerification:
		line = OutcomeLine(outcome)
	case row.Stop == GenerationStopped, row.Stop == ReviewStopped:
		line = ModelStopLine(outcome.ModelStop)
	}
	return render(row.Stop, identity, line)
}

// modelStopCauses names a generation or review stop's model call cause, in
// fixed words (store.ModelStops, issues #1634 and #1650): the model
// provider for each stop the provider caused, and the installation's model
// gateway for a call the provider never saw ("gateway", issue #1747; a
// generation stop only), and the model's answers cut at the token limit
// ("answer-truncated", issue #1846; a generation stop only). A "deadline" stop (the call's own time left no room
// to dispatch it) is not named.
var modelStopCauses = map[string]string{
	"provider-rate-limited": "Cause: the model provider rate-limited this attempt's model calls (HTTP 429) until the model gateway's retries or the call's time ran out (`model-provider-rate-limited`). " +
		"No change to the issue is needed: retry later; if it stops again, ask the installation's operator to check the model provider's rate limits or quota, or to enable or widen the model gateway's retry window.",
	"provider": "Cause: a model call to the model provider failed or did not answer in time (`model-provider`). " +
		"No change to the issue is needed: retry later; if it stops again, ask the installation's operator to check the model provider.",
	"gateway": "Cause: a model call did not reach the model provider: the installation's model gateway refused it before forwarding it, or could not be reached (`model-gateway`). " +
		"No change to the issue is needed: retry later; if it stops again, ask the installation's operator to check the worker's model gateway.",
	"provider-request-too-large": "Cause: the model provider could not take one of this attempt's model call requests, even with earlier tool results shortened (`model-provider-request-too-large`). " +
		"Splitting the issue into smaller issues may help; the installation's operator can check the provider's request limit.",
	"answer-truncated": "Cause: a model answer exceeded the per-answer output token limit and was cut off, and no further retry was available: the attempt's bounded retries were spent or could not be confirmed (`model-answer-truncated`). " +
		"Smaller, more focused issues may help; the installation's operator can check the generator's answer token limit or choose a model that makes smaller edits.",
}

// ModelStopLine renders a generation or review stop's model call stop as one
// fixed line naming its cause, or "" for a deadline stop or a value outside
// the closed set.
func ModelStopLine(stop string) string { return modelStopCauses[stop] }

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

// repairOutcomes explains each terminal verification repair hand-off
// outcome (verification_repair_handoffs.outcome) in fixed words.
var repairOutcomes = map[string]string{
	"terminal-rejection": "the repaired change was also refused, so the repair budget is spent",
	"not-authorized":     "verification repair is not enabled for this installation",
	"no-test-report":     "the project's verification has no per-test report, so no repair could be attempted",
	"exhausted":          "the repair budget was used up",
	"stale":              "the authority changed before a repair could be derived",
	"expired":            "the attempt's time ran out before a repair could start",
}

// OutcomeLine renders a verification's enumerated outcome as one fixed
// line, or "" when neither value is in its closed set: the decide reason
// (store.VerificationDecisions or store.VerificationInfrastructureDecisions)
// and the terminal repair hand-off outcome. A forwarded hand-off is not
// terminal and is never named.
func OutcomeLine(o store.StopFeedbackOutcome) string {
	var parts []string
	if slices.Contains(store.VerificationDecisions, o.Decision) || slices.Contains(store.VerificationInfrastructureDecisions, o.Decision) {
		parts = append(parts, "verification decision `"+o.Decision+"`")
	}
	if why, ok := repairOutcomes[o.Repair]; ok {
		parts = append(parts, "repair `"+o.Repair+"` ("+why+")")
	}
	if len(parts) == 0 {
		return ""
	}
	return "Outcome: " + strings.Join(parts, "; ") + "."
}

func render(stop, identity, outcome string) (string, error) {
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
	if outcome != "" {
		b.WriteString(outcome + "\n\n")
	}
	b.WriteString("What you can do: " + t.next + "\n\n")
	b.WriteString("To try again, edit the issue if needed, then remove the trigger label, wait about 30 seconds and add it again (a maintainer the installation authorizes must apply it). ")
	b.WriteString("The stops are described in " + DocsURL + ".\n\n")
	b.WriteString("<sub>Posted once for this attempt by ai-sdlc stop feedback. It contains no generated content.</sub>\n")
	if b.Len() > admissionfeedback.MaxBody {
		return "", ErrFeedback
	}
	return b.String(), nil
}

// NoteDocsURL describes the note that supersedes a stop comment.
const NoteDocsURL = "https://github.com/os-santiago/ai-sdlc/blob/main/docs/operations/admission-feedback.md#superseded-stop-comments"

// RenderNote renders the note that supersedes the issue's current stop
// comment once a later attempt of the issue opened a pull request (issue
// #1744): fixed text, the superseded stop's name and flow identity, and the
// pull request number, all journal values. It never asks for a retry, and
// it names itself the issue's current status, so the stop comment above it
// no longer reads as current. The output is a pure function of the note.
func RenderNote(n store.StopFeedbackNote) (string, error) {
	row := n.Stop
	if _, ok := templates[row.Stop]; !ok || Stage(row.Stop) != row.Stage || n.PullRequest < 1 || n.PullRequest > 2147483647 ||
		!workItemPattern(row.WorkItem) || row.Attempt < 1 || row.Attempt > 16 || row.StoppedAt.IsZero() {
		return "", ErrFeedback
	}
	var b strings.Builder
	b.WriteString(Marker + "\n")
	b.WriteString("**The earlier ai-sdlc stop on this issue no longer applies.**\n\n")
	b.WriteString("A later attempt for this issue opened pull request #" + strconv.Itoa(n.PullRequest) + ". ")
	b.WriteString("It supersedes the `" + row.Stop + "` stop reported for work item `" + row.WorkItem + "`, attempt " + strconv.Itoa(row.Attempt) +
		", stopped at " + row.StoppedAt.UTC().Truncate(time.Second).Format(time.RFC3339) + ": no retry is needed for that stop. Follow the pull request for the result.\n\n")
	b.WriteString("This is the current status for this issue: it replaces any earlier ai-sdlc stop comment here. ")
	b.WriteString("Superseded stops are described in " + NoteDocsURL + ".\n\n")
	b.WriteString("<sub>Posted once for this stop by ai-sdlc stop feedback. It contains no generated content.</sub>\n")
	if b.Len() > admissionfeedback.MaxBody {
		return "", ErrFeedback
	}
	return b.String(), nil
}
