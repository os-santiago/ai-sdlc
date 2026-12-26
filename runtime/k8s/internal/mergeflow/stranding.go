package mergeflow

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergewriter"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// Stranded publications (issue #1508,
// docs/operations/merge-controller.md#stranded-publications): a published,
// unmerged pull request whose generation, review or verification was
// recorded under another configuration than the current merge selection is
// never selected again. Strandings records each once and, after
// store.StrandingSettle, supersedes its pull request so the intake delivers
// the issue again under the current configuration. A retried publication
// (store.StrandedRetried, issue #1587) is an earlier generation's pull
// request a newer generation of the same issue replaced: it is superseded at
// once, with a comment linking the replacement, so a retry never leaves two
// open ai-sdlc pull requests for one issue.

// StrandingJournal is the stranded publication journal (*store.DB).
type StrandingJournal interface {
	ObserveMergeStrandings(context.Context, store.MergeSelection) ([]store.MergeStranding, error)
	BeginMergeSupersession(context.Context, store.MergeSelection) (store.MergeStranding, bool, error)
	MergeSupersessionLive(context.Context, store.MergeSelection, store.MergeStranding) (bool, error)
	FinishMergeSupersession(context.Context, store.MergeStranding, string, int64) error
	ReadPublishedRecord(context.Context, string) (store.PublishedRecord, error)
	ExternalReviewMergeTarget(context.Context, string, string, string) (store.ExternalReviewMergeTarget, error)
	ExpireExternalReviewRounds(context.Context) error
}

// provenHeads is what supersessionTarget reads: the publication record and
// the last external review round's pushed result.
type provenHeads interface {
	ReadPublishedRecord(context.Context, string) (store.PublishedRecord, error)
	ExternalReviewMergeTarget(context.Context, string, string, string) (store.ExternalReviewMergeTarget, error)
}

// Superseder is the supersession forge effect (*mergewriter.Writer).
type Superseder interface {
	Supersede(context.Context, mergewriter.SupersedeTarget, string, mergewriter.SupersedeFence) (string, int64, error)
}

// SupersedeBase is the only base branch a publication targets (the merge
// gate requires it, mergegate.Client.Collect).
const SupersedeBase = "main"

// supersessionTarget is the pull request a supersession may close: the
// stranding's pull request and branch, which must be the publication
// proof's, and the last head the journal proved for it, as the merge
// expectation derives it (the published commit, or the last external
// review round's pushed result). It reads the recorded proof without
// re-checking it against the current configuration, which by definition
// no longer admits a stranded publication.
func supersessionTarget(ctx context.Context, journal provenHeads, s store.MergeStranding) (mergewriter.SupersedeTarget, error) {
	f, e := journal.ReadPublishedRecord(ctx, s.PublicationID)
	if e != nil {
		return mergewriter.SupersedeTarget{}, ErrMerge
	}
	var proof store.PublicationProof
	var effects []store.PublicationEvidence
	if authority.DecodeStrict(f.Proof, &proof) != nil || authority.DecodeStrict(f.Effects, &effects) != nil || len(effects) != 4 ||
		proof.PublicationID != s.PublicationID || proof.PullRequest != s.PullRequest || proof.Branch != s.Branch {
		return mergewriter.SupersedeTarget{}, ErrMerge
	}
	target, e := journal.ExternalReviewMergeTarget(ctx, s.PublicationID, proof.CommitSHA, effects[0].Receipt.SHA)
	if e != nil {
		return mergewriter.SupersedeTarget{}, ErrMerge
	}
	return mergewriter.SupersedeTarget{PullRequest: s.PullRequest, Branch: s.Branch, HeadSHA: target.Head, BaseRef: SupersedeBase}, nil
}

// Supersession states Strandings returns.
const (
	StrandingIdle                  = "stranding-idle"
	StrandingSuperseded            = "stranding-superseded"
	StrandingMergedOutside         = "stranding-merged-outside"
	StrandingSupersessionNotSent   = "stranding-supersession-not-sent"
	StrandingSupersessionUncertain = "stranding-supersession-uncertain"
)

// SupersessionTimeout bounds one supersession: the read, the comment and
// the close, each bounded by the transport.
const SupersessionTimeout = 60 * time.Second

// SupersessionFinishTimeout bounds recording one supersession outcome. Each
// record gets its own bound, started when it is recorded (never before the
// forge calls), detached from the poll's context, so a slow send that
// succeeded is still recorded.
const SupersessionFinishTimeout = 5 * time.Second

// finishBound is the bound of one recorded supersession or branch deletion
// outcome: Runtime.StrandingFinishTimeout, never more than
// SupersessionFinishTimeout (zero means SupersessionFinishTimeout). The cap
// keeps one fenced forge write (mergewriter.RequestTimeout) plus its record
// inside store.FeedbackSendWindow, so repository quiescence still counts the
// row until its outcome is recorded (issue #1761).
func (r Runtime) finishBound() time.Duration {
	if r.StrandingFinishTimeout <= 0 || r.StrandingFinishTimeout > SupersessionFinishTimeout {
		return SupersessionFinishTimeout
	}
	return r.StrandingFinishTimeout
}

var errStrandingStale = errors.New("stranded publication no longer current")

// StrandingLine is the bounded log line of a newly stranded publication.
// It names the pull request and the closed reason only.
func StrandingLine(s store.MergeStranding) string {
	return fmt.Sprintf("merge reconciliation: merge-stranded pull_request=%d reason=%s", s.PullRequest, s.Reason)
}

// SupersessionBody is the fixed comment that closes a stranded pull
// request. It is rendered only from the closed reason, the issue number and,
// for a retried publication, the repository and the replacement pull
// request it links.
func SupersessionBody(s store.MergeStranding) string {
	if s.Reason == store.StrandedRetried {
		return fmt.Sprintf("ai-sdlc superseded this pull request: issue #%d was delivered again, and pull request #%d (https://github.com/%s/pull/%d) replaces it (reason `%s`). "+
			"This pull request is closed without merging; its ai-sdlc branch is deleted next unless it changed.", s.Issue, s.Replacement, s.Repository, s.Replacement, s.Reason)
	}
	what := map[string]string{
		store.StrandedAuthority:           "the installation's signed authority policy",
		store.StrandedIntake:              "the installation's intake configuration",
		store.StrandedExecutionProfile:    "the installation's execution profile",
		store.StrandedReviewProfile:       "the installation's independent review profile",
		store.StrandedReviewConfiguration: "the installation's review configuration (which includes the worker and model mailbox images)",
		store.StrandedRecipe:              "the verification recipe",
	}[s.Reason]
	if what == "" {
		what = "the installation's configuration"
	}
	return fmt.Sprintf("ai-sdlc superseded this pull request: %s changed after it was reviewed, so the merge controller can no longer merge it (reason `%s`). "+
		"Issue #%d is delivered again as a new generation under the current configuration; a new pull request follows if that generation passes verification and review.", what, s.Reason, s.Issue)
}

// Strandings records the publications stranded under the current merge
// selection, passing each newly stranded one to report once, then, when
// writer is set, supersedes at most one publication stranded for at least
// store.StrandingSettle: it moves it to intent, checks it is still stranded
// immediately before the first forge write, and records the outcome. A
// supersession that sent nothing returns the publication to stranded; one
// whose outcome is unknown is recorded uncertain and never sent again.
// Under a frozen authority it only records and reports.
func (r Runtime) Strandings(ctx context.Context, journal StrandingJournal, writer Superseder, report func(store.MergeStranding)) (string, error) {
	if journal == nil {
		return "", ErrMerge
	}
	p, selection, e := r.selection()
	if e != nil {
		return "", ErrMerge
	}
	// A frozen authority records and reports, but writes nothing.
	if p.Freeze {
		writer = nil
	}
	stranded, e := journal.ObserveMergeStrandings(ctx, selection)
	if e != nil {
		return "", ErrMerge
	}
	if report != nil {
		for _, s := range stranded {
			report(s)
		}
	}
	if writer == nil {
		return StrandingIdle, nil
	}
	// A planned external review round past its deadline can no longer push;
	// expire it here, since a stranded publication never reaches the
	// planner that otherwise expires it, so it stops deferring the
	// supersession.
	if journal.ExpireExternalReviewRounds(ctx) != nil {
		return "", ErrMerge
	}
	s, found, e := journal.BeginMergeSupersession(ctx, selection)
	if e != nil {
		return "", ErrMerge
	}
	if !found {
		return StrandingIdle, nil
	}
	bound := r.finishBound()
	// finish records an outcome with a fresh, detached bound started now.
	finish := func(outcome string, comment int64) error {
		record, done := context.WithTimeout(context.WithoutCancel(ctx), bound)
		defer done()
		return journal.FinishMergeSupersession(record, s, outcome, comment)
	}
	send, cancel := context.WithTimeout(ctx, SupersessionTimeout)
	defer cancel()
	target, e := supersessionTarget(send, journal, s)
	if e != nil {
		if finish(store.SupersessionNotSent, 0) != nil {
			return StrandingSupersessionNotSent, ErrMerge
		}
		return StrandingSupersessionNotSent, nil
	}
	// The fence re-reads the installation's configuration before each write:
	// a publication selectable again (a rollback during the send) or a
	// frozen authority stops it.
	fence := func(ctx context.Context) error {
		current, now, e := r.selection()
		if e != nil {
			return e
		}
		if current.Freeze || now.Repository != s.Repository {
			return errStrandingStale
		}
		live, e := journal.MergeSupersessionLive(ctx, now, s)
		if e != nil {
			return e
		}
		if !live {
			return errStrandingStale
		}
		return nil
	}
	// A retried publication is closed only in favour of a replacement that
	// can still continue (open) or already merged (Supersede checks it).
	target.Replacement = s.Replacement
	outcome, comment, e := writer.Supersede(send, target, SupersessionBody(s), fence)
	// The outcome is recorded with its own bound (finish), started after
	// the send, even when the send used up the poll's context.
	switch {
	case errors.Is(e, mergewriter.ErrSupersedeNotSent):
		if finish(store.SupersessionNotSent, 0) != nil {
			return StrandingSupersessionNotSent, ErrMerge
		}
		return StrandingSupersessionNotSent, nil
	case e != nil:
		// A write may have been sent; the comment ID is kept only on a
		// completed supersession.
		if finish(store.SupersessionUncertain, 0) != nil {
			return StrandingSupersessionUncertain, ErrMerge
		}
		return StrandingSupersessionUncertain, nil
	case outcome == mergewriter.SupersedeMergedOutside:
		if finish(store.SupersessionMerged, 0) != nil {
			return StrandingMergedOutside, ErrMerge
		}
		return StrandingMergedOutside, nil
	case outcome == mergewriter.SupersedeClosed || outcome == mergewriter.SupersedeAlreadyClosed:
		if finish(store.SupersessionSuperseded, comment) != nil {
			return StrandingSuperseded, ErrMerge
		}
		return StrandingSuperseded, nil
	default:
		if finish(store.SupersessionUncertain, 0) != nil {
			return StrandingSupersessionUncertain, ErrMerge
		}
		return StrandingSupersessionUncertain, nil
	}
}
