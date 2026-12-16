// Package readinessfeedback turns a readiness hold (an eligible issue the
// intake holds because the repository is not ready at its base revision,
// issue #1339) into one bounded issue comment that tells the author, in
// plain words, that the issue waits for the repository and starts by itself.
//
// The comment is built only from fixed templates selected by a closed cause.
// It never contains issue text, test names, test or build output, or any
// other content of the readiness run.
package readinessfeedback

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/admissionfeedback"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// ErrFeedback is the single error of rendering and of a misconfigured
// sender.
var ErrFeedback = errors.New("readiness feedback denied")

// Marker opens every readiness comment so people and tools can recognize
// it. It carries no data.
const Marker = "<!-- ai-sdlc:readiness-feedback v1 -->"

// DocsURL is the public description of repository readiness.
const DocsURL = "https://github.com/os-santiago/ai-sdlc/blob/main/docs/operations/repository-readiness.md"

var templates = map[string]string{
	store.CauseBaselineRed: "The repository's own build or tests fail on the base branch, before any change: work started now would fail " +
		"verification for that reason, not because of this issue.",
	store.CauseBaselineFlaky: "Some of the repository's own tests pass and fail on the base branch without any change (flaky tests): " +
		"verification could not tell their failures apart from a problem in the change.",
	store.CauseCacheIncomplete: "The installation's offline dependency cache is missing artifacts the repository needs on the base branch: " +
		"the build cannot resolve its dependencies, so nothing could be built or verified.",
	store.CauseVerificationUnrunnable: "The repository's build cannot run in the installation's offline sandbox on the base branch (it fails " +
		"before compiling or running any test), so verification cannot run.",
}

// Body renders the comment for a cause. The output is a pure function of the
// cause, from a closed set.
func Body(cause string) (string, error) {
	what, ok := templates[cause]
	if !ok {
		return "", ErrFeedback
	}
	var b strings.Builder
	b.WriteString(Marker + "\n")
	b.WriteString("**ai-sdlc is holding this issue until the repository is ready.**\n\n")
	b.WriteString("Reason: `" + store.LaneHoldNotReady + ": " + cause + "`. " + what + "\n\n")
	b.WriteString("Nothing is wrong with this issue and no change to it is needed. It starts by itself once the repository is ready: ")
	b.WriteString("after a fix lands on the base branch, or after the installation's operator fixes the cause and asks for a re-check. ")
	b.WriteString("Repository readiness is described in " + DocsURL + ".\n\n")
	b.WriteString("<sub>Posted once for this hold by ai-sdlc readiness feedback. It contains no generated content.</sub>\n")
	if b.Len() > admissionfeedback.MaxBody {
		return "", ErrFeedback
	}
	return b.String(), nil
}

// Journal is the at-most-once readiness feedback journal (*store.DB).
type Journal interface {
	ReadinessFeedbackCandidates(context.Context, string) ([]store.ReadinessHold, error)
	RecordReadinessFeedback(context.Context, store.ReadinessHold) (bool, error)
	SweepReadinessFeedback(context.Context, string) (int64, error)
	BeginReadinessFeedback(context.Context, string) (store.ReadinessHold, bool, error)
	ReadinessFeedbackLive(context.Context, store.ReadinessHold) (bool, error)
	ReleaseReadinessFeedback(context.Context, store.ReadinessHold) error
	FinishReadinessFeedback(context.Context, store.ReadinessHold, string, int64) error
}

// Sender records readiness holds and posts at most one journaled comment per
// step, with the admission feedback forge writer (the same repository,
// credential and single forge effect).
type Sender struct {
	Journal    Journal
	Writer     admissionfeedback.Commenter
	Repository string
	// Enabled re-reads the installation option (admission feedback) before
	// the step and again in the write fence.
	Enabled func() bool
}

var errStale = errors.New("readiness feedback no longer current")

// Step sweeps the journal, records the readiness holds found since the last
// step, then sends the oldest current pending comment, if any. It returns
// disabled, idle, sent, uncertain or superseded, or an error. The row reaches
// intent before the forge call and an intent is never sent again, so a hold
// gets at most one comment.
func (s Sender) Step(ctx context.Context) (string, error) {
	if s.Journal == nil || s.Writer == nil || s.Enabled == nil {
		return "", ErrFeedback
	}
	if !s.Enabled() {
		return "disabled", nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if _, err := s.Journal.SweepReadinessFeedback(ctx, s.Repository); err != nil {
		return "", err
	}
	holds, err := s.Journal.ReadinessFeedbackCandidates(ctx, s.Repository)
	if err != nil {
		return "", err
	}
	for _, h := range holds {
		if _, err := Body(h.Cause); err != nil {
			continue
		}
		if _, err := s.Journal.RecordReadinessFeedback(ctx, h); err != nil {
			return "", err
		}
	}
	row, ok, err := s.Journal.BeginReadinessFeedback(ctx, s.Repository)
	if err != nil || !ok {
		return "idle", err
	}
	body, err := Body(row.Cause)
	if err != nil {
		return "superseded", s.Journal.FinishReadinessFeedback(ctx, row, "superseded", 0)
	}
	var fenceErr error
	fence := func(ctx context.Context) error {
		if !s.Enabled() {
			return errStale
		}
		live, err := s.Journal.ReadinessFeedbackLive(ctx, row)
		if err != nil {
			fenceErr = err
			return err
		}
		if !live {
			return errStale
		}
		return nil
	}
	id, err := s.Writer.Comment(ctx, fence, row.IssueNumber, body)
	finish, cancelFinish := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancelFinish()
	switch {
	case fenceErr != nil && errors.Is(err, admissionfeedback.ErrNotSent):
		return "", errors.Join(fenceErr, s.Journal.ReleaseReadinessFeedback(finish, row))
	case errors.Is(err, admissionfeedback.ErrNotSent):
		return "superseded", s.Journal.FinishReadinessFeedback(finish, row, "superseded", 0)
	case err != nil:
		return "uncertain", s.Journal.FinishReadinessFeedback(finish, row, "uncertain", 0)
	}
	return "sent", s.Journal.FinishReadinessFeedback(finish, row, "sent", id)
}
