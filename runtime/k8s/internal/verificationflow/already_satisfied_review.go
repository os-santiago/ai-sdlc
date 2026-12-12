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
)

// The outcomes of the independent reviewer's confirmation of an
// already-satisfied decision (issue #1102), and the review detail of the
// stop it leads to (DecisionError.Review).
const (
	// ReviewConfirmed: the reviewer answered that the new tests exercise
	// the issue's acceptance criteria against the existing code. The stop
	// stays already-satisfied.
	ReviewConfirmed = "confirmed"
	// ReviewDisagreed: the reviewer answered that they do not. The stop
	// becomes the repairable "no-failing-test" refusal.
	ReviewDisagreed = "disagreed"
	// ReviewUncertain: no usable answer (no reviewer configuration, an
	// unavailable gateway, a failed or bounded-out call, an answer that is
	// not exactly one of the two, or no time left). The stop stays
	// already-satisfied, exactly as without the gate.
	ReviewUncertain = "uncertain"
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
}

// TestFile is one changed test file of the candidate, by repository path,
// with its content on the candidate.
type TestFile struct {
	Path    string
	Content []byte
}

// AlreadySatisfiedConfirmer asks the independent reviewer the fixed
// already-satisfied question and returns ReviewConfirmed, ReviewDisagreed or
// ReviewUncertain; any other value counts as ReviewUncertain. It is bounded
// by ctx. The reviewer is untrusted model output: its answer is used only to
// disagree. A disagreement turns an already-satisfied stop into the
// repairable "no-failing-test" refusal; nothing a reviewer answers can make
// a candidate pass, add a failure record to any other refusal, or reach the
// generator (the repair's feedback is the fixed missing-tests text).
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
// snapshot and the verified delta.
func alreadySatisfiedQuestion(repository string, issue int, title, body string, delta candidate.Delta) AlreadySatisfiedQuestion {
	q := AlreadySatisfiedQuestion{Repository: repository, IssueNumber: issue, Title: title, Body: body, AcceptanceCriteria: normalizedevent.ExtractAcceptanceCriteria(body)}
	for _, change := range delta.Changes {
		if change.After != nil {
			q.Tests = append(q.Tests, TestFile{Path: change.Path, Content: change.After.Data})
		}
	}
	return q
}

// reviewAlreadySatisfied asks confirm about an already-satisfied refusal
// while renewing the verification claim, and returns the stop to record:
// the same refusal with its review outcome, or, only when the reviewer
// disagrees, the repairable "no-failing-test" refusal (with the canonical
// empty summary, exactly as Decide's own "no-failing-test" carries it) with
// ReviewDisagreed. renew keeps the claim (it renews only when the claim is
// close to its end) and fence checks the current authority and claim; a
// failure of either is a controller stop, so nothing is recorded as a
// refusal under a lost claim. deadline bounds the question.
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
	if outcome != ReviewDisagreed {
		refused.Review = outcome
		return refused
	}
	empty := failuresummary.Empty()
	return DecisionError{Reason: "no-failing-test", Failure: &empty, CandidateResultSHA256: refused.CandidateResultSHA256, Review: ReviewDisagreed}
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

// reviewDetail is the bounded detail of a stop the reviewer's confirmation
// decided, for example "review=disagreed", or "" for any other error.
func reviewDetail(err error) string {
	var refused DecisionError
	if !errors.As(err, &refused) {
		return ""
	}
	switch refused.Review {
	case ReviewConfirmed, ReviewDisagreed, ReviewUncertain:
		return "review=" + refused.Review
	}
	return ""
}
