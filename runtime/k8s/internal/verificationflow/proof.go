package verificationflow

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/execution"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/intake"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/verification"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

type PolicyLoader func() (authority.Policy, intake.Config, string, error)

// CurrentProof is evidence for the next bounded step, never a reusable lease.
// Callers repeat it before each effect and before persisting acceptance.
func CurrentProof(ctx context.Context, db *store.DB, load PolicyLoader, id string) (verification.Command, store.VerificationCandidate, intake.Snapshot, error) {
	return currentProof(ctx, db, load, id, false, nil)
}

// CurrentProofTx uses the caller's verifier connection for every final read.
// It avoids waiting on a second pool connection while holding a handoff Tx.
func CurrentProofTx(ctx context.Context, db *store.DB, tx *sql.Tx, load PolicyLoader, id string) (verification.Command, store.VerificationCandidate, intake.Snapshot, error) {
	if tx == nil {
		return verification.Command{}, store.VerificationCandidate{}, intake.Snapshot{}, verification.ErrVerification
	}
	return currentProof(ctx, db, load, id, false, tx)
}

// CurrentPublicationProof repeats the entire signed chain using read-only
// release-manager projections. No verifier or generator identity is borrowed.
func CurrentPublicationProof(ctx context.Context, db *store.DB, load PolicyLoader, id string) (verification.Command, store.VerificationCandidate, intake.Snapshot, error) {
	return currentProof(ctx, db, load, id, true, nil)
}
func currentProof(ctx context.Context, db *store.DB, load PolicyLoader, id string, publication bool, tx *sql.Tx) (verification.Command, store.VerificationCandidate, intake.Snapshot, error) {
	reject := func() (verification.Command, store.VerificationCandidate, intake.Snapshot, error) {
		return verification.Command{}, store.VerificationCandidate{}, intake.Snapshot{}, verification.ErrVerification
	}
	unavailable := func() (verification.Command, store.VerificationCandidate, intake.Snapshot, error) {
		return verification.Command{}, store.VerificationCandidate{}, intake.Snapshot{}, store.ErrObservationUnavailable
	}
	readVerification := db.ReadVerification
	readCandidate := db.ReadVerificationCandidate
	readSnapshot := execution.CandidateSnapshot
	if publication {
		readVerification = db.ReadPublicationVerification
		readCandidate = db.ReadPublicationCandidate
		readSnapshot = execution.PublicationSnapshot
	}
	if tx != nil {
		readVerification = func(ctx context.Context, id string) (store.VerificationRequest, error) {
			return store.ReadVerificationTx(ctx, tx, id)
		}
		readCandidate = func(ctx context.Context, id string) (store.VerificationCandidate, error) {
			return store.ReadVerificationCandidateTx(ctx, tx, id)
		}
		readSnapshot = func(ctx context.Context, _ *store.DB, p authority.Policy, cfg intake.Config, c execution.Command) (intake.Snapshot, error) {
			return execution.CandidateSnapshotTx(ctx, tx, p, cfg, c)
		}
	}
	r, err := readVerification(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrObservationUnavailable) {
			return unavailable()
		}
		return reject()
	}
	p, config, profile, err := load()
	if err != nil || !BoundManifest(p) {
		// The installed manifest registry follows each policy load; a
		// transient mismatch is unavailable evidence, never a rejection.
		return unavailable()
	}
	if !workspacebundle.ValidDigest(profile) {
		return reject()
	}
	var receipt authority.Receipt
	if authority.DecodeStrict(r.Receipt, &receipt) != nil || authority.Digest(r.Payload) != r.PayloadDigest {
		return reject()
	}
	c, err := verification.Verify(p, receipt, r.Payload, time.Now())
	if err != nil || c.ID() != r.ID || c.CandidateID != r.CandidateID || !time.UnixMilli(c.ExpiresAt).Equal(r.ExpiresAt) {
		return reject()
	}
	candidate, err := readCandidate(ctx, c.CandidateID)
	if errors.Is(err, store.ErrObservationUnavailable) {
		return unavailable()
	}
	if err != nil || verification.MatchLedger(c, candidate) != nil {
		return reject()
	}
	var original authority.Receipt
	if authority.DecodeStrict(candidate.Receipt, &original) != nil {
		return reject()
	}
	generated, err := execution.Verify(p, original, candidate.Payload, time.Now())
	if err != nil || generated.ProfileSHA256 != profile || generated.ID() != c.CandidateID || generated.WorkItemID != c.WorkItemID || generated.Repository != c.Repository || generated.SourceSHA != c.SourceSHA || generated.Generation != c.Generation || generated.IssueNumber != c.IssueNumber || c.ExpiresAt > generated.ExpiresAt {
		return reject()
	}
	snapshot, err := readSnapshot(ctx, db, p, config, generated)
	if errors.Is(err, store.ErrObservationUnavailable) {
		return unavailable()
	}
	return finishProof(ctx, c, candidate, snapshot, err, p, config, profile, load, func(latest authority.Policy) error {
		_, err := verification.Verify(latest, receipt, r.Payload, time.Now())
		return err
	})
}

// finishProof is currentProof's last step: it checks the snapshot readSnapshot
// returned (with its error snapErr) against the verified command, loads the
// policy again and re-verifies the receipt under it (reverify), and only then
// names a stale snapshot or accepts the proof.
//
// Unchanged evidence that comes back stale (execution.ErrSnapshotStale or
// execution.ErrIssueObservationStale, both with the validated snapshot) still
// runs every check, so a changed revision, recipe, policy or receipt refuses
// at once; it is named stale only when all of them pass. A stale issue
// observation is a refusal on every path of its branch, so no success is
// reachable from it, and a failed reload there stays a refusal too (as before
// issue #1861), never a retry.
func finishProof(ctx context.Context, c verification.Command, candidate store.VerificationCandidate, snapshot intake.Snapshot, snapErr error, p authority.Policy, config intake.Config, profile string, load PolicyLoader, reverify func(authority.Policy) error) (verification.Command, store.VerificationCandidate, intake.Snapshot, error) {
	refuse := func(err error) (verification.Command, store.VerificationCandidate, intake.Snapshot, error) {
		return verification.Command{}, store.VerificationCandidate{}, intake.Snapshot{}, err
	}
	switch {
	case errors.Is(snapErr, execution.ErrIssueObservationStale):
		if recheckProof(ctx, c, snapshot, p, config, profile, load, reverify) != nil {
			return refuse(verification.ErrVerification)
		}
		return refuse(issueObservationStale{})
	case errors.Is(snapErr, execution.ErrSnapshotStale):
		if err := recheckProof(ctx, c, snapshot, p, config, profile, load, reverify); err != nil {
			return refuse(err)
		}
		return refuse(evidenceStale{wait: intake.EvidenceRefreshWait(config.PollSeconds)})
	case snapErr != nil:
		return refuse(verification.ErrVerification)
	}
	if err := recheckProof(ctx, c, snapshot, p, config, profile, load, reverify); err != nil {
		return refuse(err)
	}
	return c, candidate, snapshot, nil
}

// recheckProof returns nil when the snapshot still matches the command and a
// fresh policy load is the same policy, configuration and profile under which
// the receipt still verifies; store.ErrObservationUnavailable when the reload
// fails, the context ended or the manifest is not bound; and
// verification.ErrVerification for any change.
func recheckProof(ctx context.Context, c verification.Command, snapshot intake.Snapshot, p authority.Policy, config intake.Config, profile string, load PolicyLoader, reverify func(authority.Policy) error) error {
	_, selected := verification.SelectRecipe(c.Repository, snapshot.Issue.Body)
	if snapshot.Revision != c.IssueRevision || !selected {
		return verification.ErrVerification
	}
	latest, latestConfig, latestProfile, err := load()
	if err != nil || ctx.Err() != nil || !BoundManifest(latest) {
		return store.ErrObservationUnavailable
	}
	if latestProfile != profile || latest.Revision() != p.Revision() || latestConfig.Digest() != config.Digest() || ctx.Err() != nil {
		return verification.ErrVerification
	}
	if reverify(latest) != nil {
		return verification.ErrVerification
	}
	return nil
}

// evidenceStale refuses a proof whose only fault is issue evidence behind a
// stale repository intake watermark (execution.ErrSnapshotStale): the
// snapshot is unchanged and every other check passed, but no complete intake
// scan has run (for example while GitHub answers 5xx). A single issue's old
// observation while scans are healthy is rejected instead. It unwraps to store.ErrObservationUnavailable, so a queued request is
// observed again before its expiry instead of being rejected, and every
// caller that requires a current proof still refuses. EvidenceWait bounds how
// long an in-flight step may wait for a complete scan (awaitFreshProof);
// waiting never extends a claim or the command's expiry.
type evidenceStale struct{ wait time.Duration }

func (e evidenceStale) Error() string               { return "verification issue evidence is stale" }
func (e evidenceStale) Unwrap() error               { return store.ErrObservationUnavailable }
func (e evidenceStale) EvidenceWait() time.Duration { return e.wait }

// issueObservationStale refuses a proof whose only fault is that the issue's
// own observation is older than the evidence window while intake scans
// complete (execution.ErrIssueObservationStale): no complete scan is known to
// refresh it, so nothing waits for it. It unwraps to verification.ErrVerification,
// a rejection exactly as before; it only names the cause (issue #1861).
type issueObservationStale struct{}

func (issueObservationStale) Error() string { return "verification issue observation is stale" }
func (issueObservationStale) Unwrap() error { return verification.ErrVerification }

// evidenceRetry is the pause between proof checks while the only refusal is
// stale issue evidence.
var evidenceRetry = 3 * time.Second

// evidenceClaimReserve is the claim time an evidence wait leaves for the
// check that follows it and the caller's renewal.
const evidenceClaimReserve = 15 * time.Second

// evidenceWaitLimited is awaitFreshProof's stale refusal when claimUntil (less
// evidenceClaimReserve), not the refusal's own bound or the context, ended
// the wait: too little time was left before claimUntil for another pause and
// check. It unwraps to the stale refusal, so every caller that refuses a
// stale proof still refuses it; fenceWait reads it to tell which limit
// refused the wait.
type evidenceWaitLimited struct{ error }

func (e evidenceWaitLimited) Unwrap() error { return e.error }

// awaitFreshProof calls check until it returns anything other than a
// stale-evidence refusal (evidenceStale), and returns that result. While the
// refusal is stale it checks again every evidenceRetry, until the refusal's
// own bound (at most intake.MaxEvidenceRefreshWait), evidenceClaimReserve
// before claimUntil, or the end of ctx, whichever comes first; it then
// returns the stale refusal, wrapped in evidenceWaitLimited when the bound
// before claimUntil came first (a tie goes to the refusal's own bound). Every check is a complete proof, so a changed
// snapshot, policy or receipt during the wait ends it at once by its own
// refusal. It never renews the claim: claimUntil is read before each pause,
// so only a renewal made elsewhere could move it.
func awaitFreshProof(ctx context.Context, claimUntil func() time.Time, check func() (verification.Command, error)) (verification.Command, error) {
	return awaitFreshProofPausing(ctx, claimUntil, check, func() {})
}

// awaitFreshProofPausing is awaitFreshProof that calls paused each time it
// starts a pause between checks, so a caller can tell a wait that waited
// (also one the context ended during its first pause) from one that did not.
func awaitFreshProofPausing(ctx context.Context, claimUntil func() time.Time, check func() (verification.Command, error), paused func()) (verification.Command, error) {
	var waitUntil time.Time
	for {
		c, err := check()
		var stale interface{ EvidenceWait() time.Duration }
		if err == nil || !errors.As(err, &stale) || stale.EvidenceWait() <= 0 || ctx.Err() != nil {
			return c, err
		}
		if waitUntil.IsZero() {
			waitUntil = time.Now().Add(min(stale.EvidenceWait(), intake.MaxEvidenceRefreshWait))
		}
		limit := waitUntil
		if end := claimUntil().Add(-evidenceClaimReserve); end.Before(limit) {
			limit = end
		}
		if !time.Now().Add(evidenceRetry).Before(limit) {
			if limit.Before(waitUntil) {
				return c, evidenceWaitLimited{err}
			}
			return c, err
		}
		paused()
		timer := time.NewTimer(evidenceRetry)
		select {
		case <-ctx.Done():
			timer.Stop()
			return c, err
		case <-timer.C:
		}
	}
}

// BoundManifest reports whether the installed manifest registry holds exactly
// the manifest the policy binds. For a policy that binds none, a built-in
// reference requires no installed manifest at all (one then belongs to
// another policy load), and any other repository requires that no installed
// manifest names it.
func BoundManifest(p authority.Policy) bool {
	_, ok := project.BoundOrNone(p.Repository, p.ProjectSHA256)
	return ok
}
