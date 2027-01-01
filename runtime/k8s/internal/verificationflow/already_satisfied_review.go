package verificationflow

import (
	"context"
	"errors"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/failuresummary"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/normalizedevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/platform/metrics"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repositorytests"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// The outcomes of the independent reviewer's confirmation of an
// already-satisfied decision (issue #1102), and the review detail of the
// stop it leads to (DecisionError.Review). Since issue #1337 only
// ReviewConfirmed records the already-satisfied stop, which the flow
// console and the delivery funnel count as resolved; every other outcome
// records the "no-failing-test" refusal (unconfirmedAlreadySatisfied).
const (
	// ReviewConfirmed: the reviewer answered that the tests show the
	// issue's acceptance criteria hold on the existing code. The stop is
	// already-satisfied.
	ReviewConfirmed = "confirmed"
	// ReviewDisagreed: the reviewer answered that they do not.
	ReviewDisagreed = "disagreed"
	// ReviewUncertain: no usable answer (no reviewer configuration, an
	// unavailable gateway, a failed or bounded-out call, an answer that is
	// not exactly one of the two, or no time left).
	ReviewUncertain = "uncertain"
	// ReviewNotAsked: the verifier has no reviewer to ask (verification
	// repair is off, which is the only installation that wires one). Never
	// a reviewer's answer, and not counted by the review metric.
	ReviewNotAsked = "not-asked"
)

// AlreadySatisfiedQuestion is the data the independent reviewer reads to
// answer the fixed already-satisfied question: the signed issue snapshot's
// title, body and acceptance criteria, and the candidate's changed test
// files (an already-satisfied candidate changes nothing else). All of it is
// untrusted repository or issue data that verification already holds; none
// of it is run output.
type AlreadySatisfiedQuestion struct {
	Repository         string
	IssueNumber        int
	Title, Body        string
	AcceptanceCriteria []string
	Tests              []TestFile
	// Evidence is the decision's evidence kind
	// (repositorytests.EvidenceNewTests or EvidenceModifiedFiles), which
	// selects the fixed sentence saying what verification established.
	Evidence string
}

// TestFile is one changed test file of the candidate, by repository path,
// with its content on the candidate and, for a file that exists at the base
// revision, its content there (Before, nil for an added file), so the
// reviewer judges what the candidate added to an existing test file
// (issue #1337).
type TestFile struct {
	Path    string
	Content []byte
	Before  []byte
}

// AlreadySatisfiedConfirmer asks the independent reviewer the fixed
// already-satisfied question and returns ReviewConfirmed, ReviewDisagreed or
// ReviewUncertain; any other value counts as ReviewUncertain. It is bounded
// by ctx. The reviewer is untrusted model output, and since issue #1337 its
// answer is used only to confirm: only ReviewConfirmed records the
// already-satisfied stop; anything else records the "no-failing-test"
// refusal (unconfirmedAlreadySatisfied). Nothing a reviewer answers can
// make a candidate pass, add a failure record to any refusal, or reach the
// generator.
// reviewflow.AlreadySatisfiedReviewer implements it.
type AlreadySatisfiedConfirmer func(ctx context.Context, q AlreadySatisfiedQuestion) string

// maxAlreadySatisfiedReview bounds the reviewer's confirmation, whatever
// the reviewer profile's call window: the claim is renewed meanwhile, and the
// command's expiry bounds it too.
const maxAlreadySatisfiedReview = 10 * time.Minute

// alreadySatisfiedStopMargin is the time kept before the command's expiry
// for recording the stop after the reviewer's answer: a refusal is recorded
// only while the command is live.
const alreadySatisfiedStopMargin = 30 * time.Second

// alreadySatisfiedQuestion builds the reviewer's data from the signed issue
// snapshot, the verified delta and the base tree (BuildTrees checked it
// against the delta's base identities), which gives a modified file's base
// content.
func alreadySatisfiedQuestion(repository string, issue int, title, body string, delta candidate.Delta, base workspacebundle.Bundle) AlreadySatisfiedQuestion {
	q := AlreadySatisfiedQuestion{Repository: repository, IssueNumber: issue, Title: title, Body: body, AcceptanceCriteria: normalizedevent.ExtractAcceptanceCriteria(body)}
	before := map[string][]byte{}
	for _, f := range base.Files {
		before[f.Path] = f.Data
	}
	for _, change := range delta.Changes {
		if change.After != nil {
			f := TestFile{Path: change.Path, Content: change.After.Data}
			if change.Before != nil {
				f.Before = before[change.Path]
			}
			q.Tests = append(q.Tests, f)
		}
	}
	return q
}

// reviewAlreadySatisfied asks confirm about an already-satisfied refusal
// while renewing the verification claim, and returns the stop to record:
// the same refusal with ReviewConfirmed, or, for any other outcome,
// unconfirmedAlreadySatisfied. renew keeps the claim (it renews only when
// the claim is close to its end) and fence checks the current authority and
// claim; a failure of either is a controller stop, so nothing is recorded as
// a refusal under a lost claim. deadline bounds the question.
func reviewAlreadySatisfied(ctx context.Context, confirm AlreadySatisfiedConfirmer, q AlreadySatisfiedQuestion, refused DecisionError, deadline time.Time, renew, fence func() error) error {
	outcome := ReviewUncertain
	if limit := time.Now().Add(maxAlreadySatisfiedReview); deadline.After(limit) {
		deadline = limit
	}
	if time.Until(deadline) > 0 {
		callCtx, cancel := context.WithDeadline(ctx, deadline)
		done := make(chan string, 1)
		go func() {
			answer := ReviewUncertain
			defer func() {
				// A panic in the reviewer is an uncertain answer.
				_ = recover()
				done <- answer
			}()
			answer = confirm(callCtx, q)
		}()
		ticker := time.NewTicker(10 * time.Second)
		renewed := true
	wait:
		for {
			select {
			case outcome = <-done:
				break wait
			case <-ticker.C:
				if renewed && renew() != nil {
					renewed = false
					cancel()
				}
			}
		}
		ticker.Stop()
		cancel()
		if !renewed {
			metrics.AlreadySatisfiedReview(ReviewUncertain)
			return ControllerError{"already-satisfied-review-renew"}
		}
	}
	switch outcome {
	case ReviewConfirmed, ReviewDisagreed:
	default:
		outcome = ReviewUncertain
	}
	metrics.AlreadySatisfiedReview(outcome)
	if renew() != nil || fence() != nil {
		return ControllerError{"authority"}
	}
	if outcome == ReviewConfirmed {
		refused.Review = outcome
		return refused
	}
	return unconfirmedAlreadySatisfied(refused, outcome)
}

// unconfirmedAlreadySatisfied is the stop of an already-satisfied decision
// the independent reviewer did not confirm (review is ReviewDisagreed,
// ReviewUncertain or ReviewNotAsked): the "no-failing-test" refusal, which
// the flow console and the delivery funnel never count as resolved (issue
// #1337). Whether it keeps a repair depends on the evidence kind:
//
//   - modified-file evidence (repositorytests.EvidenceModifiedFiles): the
//     report shows only that the modified files' tests ran and passed on the
//     base code, not that the added lines ran or assert anything. The stop
//     is exactly decide/v11's: the repairable refusal with the canonical
//     empty summary, so verification repair (when enabled) asks once for a
//     test that fails on the base code;
//   - new-test evidence (repositorytests.EvidenceNewTests): no failure
//     record, so no repair, as decide/v7's already-satisfied stop had none.
//     A repair asked for a failing test cannot add a behaviour the base
//     already has, and when the reviewer is right that the new tests miss
//     the criteria, the work needs a rewritten issue or an operator. Before
//     issue #1337 a disagreement here was repaired once, and an uncertain
//     or unasked decision was recorded as the resolved already-satisfied.
func unconfirmedAlreadySatisfied(refused DecisionError, review string) DecisionError {
	stop := DecisionError{Reason: "no-failing-test", CandidateResultSHA256: refused.CandidateResultSHA256, Review: review, Evidence: refused.Evidence}
	if refused.Evidence == repositorytests.EvidenceModifiedFiles {
		empty := failuresummary.Empty()
		stop.Failure = &empty
	}
	return stop
}

// settleAlreadySatisfied is the step runWithMailbox takes right after the
// comparison. Any error other than an already-satisfied refusal is returned
// unchanged. An already-satisfied refusal goes to ask (the reviewer's
// confirmation, issue #1102) only with verification repair and a reviewer.
// Otherwise nothing can confirm it, so it is unconfirmed with review
// not-asked and never recorded as resolved (issue #1337).
func settleAlreadySatisfied(e error, repairable bool, confirm AlreadySatisfiedConfirmer, ask func(DecisionError) error) error {
	refused, ok := alreadySatisfiedRefusal(e)
	if !ok {
		return e
	}
	if !repairable || confirm == nil {
		return unconfirmedAlreadySatisfied(refused, ReviewNotAsked)
	}
	return ask(refused)
}

// alreadySatisfiedRefusal reports whether err is an already-satisfied
// refusal, and returns it.
func alreadySatisfiedRefusal(err error) (DecisionError, bool) {
	var refused DecisionError
	if !errors.As(err, &refused) || refused.Reason != repositorytests.AlreadySatisfied {
		return DecisionError{}, false
	}
	return refused, true
}

// reviewDetail is the bounded detail of a stop an already-satisfied
// decision led to, for example "review=disagreed evidence=modified-files",
// or "" for any other error.
func reviewDetail(err error) string {
	var refused DecisionError
	if !errors.As(err, &refused) {
		return ""
	}
	detail := ""
	switch refused.Review {
	case ReviewConfirmed, ReviewDisagreed, ReviewUncertain, ReviewNotAsked:
		detail = "review=" + refused.Review
	default:
		return ""
	}
	switch refused.Evidence {
	case repositorytests.EvidenceNewTests, repositorytests.EvidenceModifiedFiles:
		detail += " evidence=" + refused.Evidence
	}
	return detail
}
