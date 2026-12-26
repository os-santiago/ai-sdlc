package stopfeedback

import (
	"context"
	"errors"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/admissionfeedback"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// Journal is the at-most-once stop feedback journal (*store.DB).
type Journal interface {
	StopFeedbackCandidates(context.Context, string) ([]store.StopCandidate, error)
	RecordStopFeedback(context.Context, store.StopFeedback) (bool, error)
	SweepStopFeedback(context.Context, string) (int64, error)
	BeginStopFeedback(context.Context, string) (store.StopFeedback, bool, error)
	StopFeedbackLive(context.Context, store.StopFeedback) (bool, error)
	ReleaseStopFeedback(context.Context, store.StopFeedback) error
	FinishStopFeedback(context.Context, store.StopFeedback, string, int64) error
	ReadStopFeedbackOutcome(context.Context, store.StopFeedback) (store.StopFeedbackOutcome, error)
	// The note that supersedes a posted stop comment (issue #1744).
	SweepStopFeedbackNotes(context.Context, string) (int64, error)
	RecordStopFeedbackNotes(context.Context, string) (int64, error)
	BeginStopFeedbackNote(context.Context, string) (store.StopFeedbackNote, bool, error)
	StopFeedbackNoteLive(context.Context, store.StopFeedbackNote) (bool, error)
	ReleaseStopFeedbackNote(context.Context, store.StopFeedbackNote) error
	FinishStopFeedbackNote(context.Context, store.StopFeedbackNote, string, int64) error
}

// Sender records terminal stops and posts at most one journaled comment per
// step. Each lane's stop gets its own comment (one per issue and work item),
// naming the lane's flow identity and replacing, for the reader, any earlier
// stop comment on the issue: a relabeled issue's new lane reports its own
// stop with its current reason. It reuses the admission feedback forge writer
// (admissionfeedback.Writer): the same single repository, the same
// publication credential and the same one forge effect, creating one comment.
type Sender struct {
	Journal    Journal
	Writer     admissionfeedback.Commenter
	Repository string
	// Enabled re-reads the installation option (admission feedback) before
	// the step and again in the write fence.
	Enabled func() bool
}

var errStale = errors.New("stop feedback no longer current")

// Step sweeps the journal, records the terminal stops found since the last
// step, then sends the oldest current pending comment, if any; when there is
// none, it sends at most one note that supersedes a stop comment (note,
// issue #1744). It returns a
// bounded outcome: disabled, idle, sent, uncertain or superseded, or an
// error (a journal failure, including a write fence whose currency read
// failed: that row returns to pending, unsent). The row
// reaches intent before the forge call, and an intent is never sent again,
// so a comment is posted at most once per issue and work item.
func (s Sender) Step(ctx context.Context) (string, error) {
	if s.Journal == nil || s.Writer == nil || s.Enabled == nil {
		return "", ErrFeedback
	}
	if !s.Enabled() {
		return "disabled", nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if _, err := s.Journal.SweepStopFeedback(ctx, s.Repository); err != nil {
		return "", err
	}
	candidates, err := s.Journal.StopFeedbackCandidates(ctx, s.Repository)
	if err != nil {
		return "", err
	}
	for _, c := range candidates {
		stop := Classify(c)
		if stop == "" {
			continue
		}
		if _, err := s.Journal.RecordStopFeedback(ctx, store.StopFeedback{Repository: c.Repository, IssueNumber: c.IssueNumber, WorkItem: c.WorkItem,
			Attempt: c.Attempt, IntakeGeneration: c.IntakeGeneration, Stage: Stage(stop), Stop: stop, StoppedAt: c.StoppedAt}); err != nil {
			return "", err
		}
	}
	row, ok, err := s.Journal.BeginStopFeedback(ctx, s.Repository)
	if err != nil {
		return "idle", err
	}
	if !ok {
		// No stop comment to send: the step may send a note instead.
		return s.note(ctx)
	}
	// The enumerated outcome is optional: a failed read sends the comment
	// without it.
	outcome, err := s.Journal.ReadStopFeedbackOutcome(ctx, row)
	if err != nil {
		outcome = store.StopFeedbackOutcome{}
	}
	body, err := Render(row, outcome)
	if err != nil {
		// Never sent: the journal's stop no longer renders.
		return "superseded", s.Journal.FinishStopFeedback(ctx, row, "superseded", 0)
	}
	// The fence blocks the send both when the stop is no longer current and
	// when its currency could not be read; only the first is superseded.
	var fenceErr error
	fence := func(ctx context.Context) error {
		if !s.Enabled() {
			return errStale
		}
		live, err := s.Journal.StopFeedbackLive(ctx, row)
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
		// Not sent and not shown stale: retry next step. A failed release
		// leaves the intent to age to uncertain. Either way the step fails,
		// so the loop counts it.
		return "", errors.Join(fenceErr, s.Journal.ReleaseStopFeedback(finish, row))
	case errors.Is(err, admissionfeedback.ErrNotSent):
		return "superseded", s.Journal.FinishStopFeedback(finish, row, "superseded", 0)
	case err != nil:
		return "uncertain", s.Journal.FinishStopFeedback(finish, row, "uncertain", 0)
	}
	return "sent", s.Journal.FinishStopFeedback(finish, row, "sent", id)
}

// note sweeps the notes, records the stop comments a later pull request of
// their issue supersedes, then sends the oldest current pending note, if any
// (issue #1744). A note reaches intent before the forge call and an intent
// is never sent again, so each stop comment gets at most one note. Its
// outcomes are note-sent, note-uncertain and note-superseded, or idle.
func (s Sender) note(ctx context.Context) (string, error) {
	if _, err := s.Journal.SweepStopFeedbackNotes(ctx, s.Repository); err != nil {
		return "", err
	}
	if _, err := s.Journal.RecordStopFeedbackNotes(ctx, s.Repository); err != nil {
		return "", err
	}
	note, ok, err := s.Journal.BeginStopFeedbackNote(ctx, s.Repository)
	if err != nil || !ok {
		return "idle", err
	}
	body, err := RenderNote(note)
	if err != nil {
		unrendered, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		return "note-superseded", s.Journal.FinishStopFeedbackNote(unrendered, note, "superseded", 0)
	}
	var fenceErr error
	fence := func(ctx context.Context) error {
		if !s.Enabled() {
			return errStale
		}
		live, err := s.Journal.StopFeedbackNoteLive(ctx, note)
		if err != nil {
			fenceErr = err
			return err
		}
		if !live {
			return errStale
		}
		return nil
	}
	id, err := s.Writer.Comment(ctx, fence, note.Stop.IssueNumber, body)
	// The outcome's own bound starts after the forge call, which may take
	// longer than it (as Step does): a slow, successful post is still
	// recorded sent with its comment ID.
	finish, cancelFinish := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancelFinish()
	switch {
	case fenceErr != nil && errors.Is(err, admissionfeedback.ErrNotSent):
		return "", errors.Join(fenceErr, s.Journal.ReleaseStopFeedbackNote(finish, note))
	case errors.Is(err, admissionfeedback.ErrNotSent):
		return "note-superseded", s.Journal.FinishStopFeedbackNote(finish, note, "superseded", 0)
	case err != nil:
		return "note-uncertain", s.Journal.FinishStopFeedbackNote(finish, note, "uncertain", 0)
	}
	return "note-sent", s.Journal.FinishStopFeedbackNote(finish, note, "sent", id)
}
