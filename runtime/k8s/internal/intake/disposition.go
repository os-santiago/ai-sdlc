package intake

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// The dependency disposition gate (issue #1732 stage 3,
// docs/architecture/vulnerability-intake.md#factory-routing): an authorized
// dependency advisory issue is decided by the reviewed catalog's
// maven-dependency-disposition before anything generates for it. The gate
// runs first in the recording transaction, before the repository lane and
// the readiness gate: a not_affected issue needs neither a lane nor a ready
// baseline (the disposition resolves dependencies, it runs no tests), so a
// busy lane or a red baseline never delays its close. A released issue then
// takes the lane and readiness checks like any eligible revision, in the
// same transaction.
//
// Per eligible snapshot, under a savepoint, with the issue's hold locked
// before its rows:
//
//   - open rows of other content revisions of the issue are superseded
//     (revision-changed): the row and the hold are keyed by revision, so a
//     new revision runs the gate again;
//   - a terminal not-affected row of this revision keeps the issue held
//     (dependency-not-affected) while the gate applies; with the gate off
//     or the authorization gone the issue goes through and the row stays
//     as history (its state never changes: migration 0102's trigger);
//   - a to-generation row lets the issue through;
//   - with no row, an issue the gate applies to is held
//     (dependency-pending) and its row is requested once admission accepted
//     the held revision; any other issue goes through;
//   - an open row is released to generation when the gate no longer applies
//     (disabled), the signed policy changed (policy-changed), or it expired
//     or its lease lapsed (disposition-expired); a decided row is settled:
//     not_affected becomes the terminal hold with its comment intent, any
//     other verdict is released with the verdict as reason; otherwise the
//     issue stays held while the worker runs it.
//
// A release ends the issue's hold in the transaction that goes on to record
// its eligible revision, so no release is ever lost and none is ever
// without its revision. When the gate cannot run (a schema or role
// provisioning older than migration 0102), the issue is recorded as before
// and counted (DispositionUnavailable).

// dispositionAction is what the gate does for one snapshot.
type dispositionAction int

const (
	// dispositionPass: no disposition applies, or the row is
	// to-generation; the issue goes on to the lane and readiness checks.
	dispositionPass dispositionAction = iota
	// dispositionWait: held pending, no row yet (admission has not
	// accepted the held revision).
	dispositionWait
	// dispositionRequest: request the row and hold pending.
	dispositionRequest
	// dispositionHoldPending: an open row is in time; renew it and hold.
	dispositionHoldPending
	// dispositionSettle: a decided not_affected row becomes terminal.
	dispositionSettle
	// dispositionHoldTerminal: a not-affected row keeps the issue held.
	dispositionHoldTerminal
	// dispositionRelease: an open row goes to generation with a reason.
	dispositionRelease
)

// dispositionInput is what the decision reads: the live row of the
// revision (Found), whether the gate applies to the snapshot, whether
// admission accepted the held revision, the current policy revision and
// the database clock.
type dispositionInput struct {
	Found bool
	Row   store.Disposition
	// Applies: the gate is on and the issue is an authorized advisory.
	// Refused: the gate is on and the authorization was definitely
	// refused (an open row is released as unauthorized, not disabled).
	Applies   bool
	Refused   bool
	Accepted  bool
	Authority string
	Now       time.Time
}

// decideDisposition is the gate's pure decision: an action and, for a
// release, its reason.
func decideDisposition(in dispositionInput) (dispositionAction, string) {
	if !in.Found {
		switch {
		case !in.Applies:
			return dispositionPass, ""
		case in.Accepted:
			return dispositionRequest, ""
		default:
			return dispositionWait, ""
		}
	}
	switch in.Row.State {
	case store.DispositionNotAffected:
		// The row is terminal history; it holds the issue only while the
		// gate applies, so the switch and a revoked authorization always
		// let the issue through (an A->B->A edit included). A policy
		// change alone keeps it: the content revision and its
		// authorization are unchanged.
		if !in.Applies {
			return dispositionPass, ""
		}
		return dispositionHoldTerminal, ""
	case store.DispositionToGeneration:
		return dispositionPass, ""
	case store.DispositionPending, store.DispositionRunning, store.DispositionDecided:
	default:
		// A superseded row is never live; anything else is unknown and
		// goes to generation, the flow without a disposition.
		return dispositionPass, ""
	}
	switch {
	case !in.Applies && in.Refused:
		return dispositionRelease, store.ReleaseUnauthorized
	case !in.Applies:
		return dispositionRelease, store.ReleaseDisabled
	case in.Row.AuthorityRevision != in.Authority:
		return dispositionRelease, store.ReleasePolicyChanged
	}
	if in.Row.State == store.DispositionDecided {
		if in.Row.Verdict == store.VerdictNotAffected {
			return dispositionSettle, ""
		}
		return dispositionRelease, in.Row.Verdict
	}
	if !in.Now.Before(in.Row.ExpiresAt) {
		return dispositionRelease, store.ReleaseDispositionExpired
	}
	if in.Row.State == store.DispositionRunning && (in.Row.LeaseUntil == nil || !in.Now.Before(*in.Row.LeaseUntil)) {
		return dispositionRelease, store.ReleaseDispositionExpired
	}
	return dispositionHoldPending, ""
}

// DispositionRelease is an issue whose disposition this scan released to
// generation, with the reason, or settled as not affected (Reason
// store.DispositionNotAffected).
type DispositionRelease struct {
	Issue  int
	Reason string
}

// dispositionOutcome is what the gate did for one snapshot.
type dispositionOutcome struct {
	hold *Hold
	// released is the release reason recorded this scan, or
	// store.DispositionNotAffected when a verdict was settled.
	released    string
	unavailable bool
}

// dispositionApplies reports whether the gate decides an issue: the
// installation enables dispositions (Poller.Dispositions) and the issue is
// an authorized dependency advisory (authorization.go).
func (p Poller) dispositionApplies(auth authorization) bool {
	return p.Dispositions && auth.state == authorizationGranted
}

// bodySHA256 is the digest of the issue body the disposition decides.
func bodySHA256(body string) string {
	sum := sha256.Sum256([]byte(body))
	return hex.EncodeToString(sum[:])
}

// dispositionGate runs the gate for an eligible snapshot in the recording
// transaction, under a savepoint. generation is the issue's head
// generation and queuedHead reports whether that head is this content's
// admission-only revision (only then can admission have accepted it).
func (p Poller) dispositionGate(ctx context.Context, tx *sql.Tx, snapshot Snapshot, auth authorization, generation int64, queuedHead bool) (dispositionOutcome, error) {
	if _, err := tx.ExecContext(ctx, `SAVEPOINT intake_disposition_gate`); err != nil {
		return dispositionOutcome{}, err
	}
	unavailable := func() (dispositionOutcome, error) {
		if _, err := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT intake_disposition_gate`); err != nil {
			return dispositionOutcome{}, err
		}
		return dispositionOutcome{unavailable: true}, nil
	}
	repository, issue := snapshot.Repository, snapshot.Issue.Number
	if store.LockDispositionHold(ctx, tx, repository, issue) != nil {
		return unavailable()
	}
	if _, err := store.SupersedeDispositions(ctx, tx, repository, issue, snapshot.Revision, store.SupersededRevision); err != nil {
		return unavailable()
	}
	row, found, now, err := store.LockDisposition(ctx, tx, repository, issue, snapshot.Revision)
	if err != nil {
		return unavailable()
	}
	in := dispositionInput{Found: found, Row: row, Applies: p.dispositionApplies(auth), Refused: p.Dispositions && auth.state == authorizationRefused, Authority: snapshot.AuthorityRevision, Now: now}
	if !found && in.Applies && queuedHead {
		if in.Accepted, err = store.AdmissionAccepted(ctx, tx, repository, issue, snapshot.Revision, generation); err != nil {
			return unavailable()
		}
	}
	action, reason := decideDisposition(in)
	var out dispositionOutcome
	holdOn := func(reason, base string) error {
		fresh, err := store.HoldIssueDisposition(ctx, tx, repository, issue, reason, base)
		if err != nil {
			return err
		}
		out.hold = &Hold{Issue: issue, Reason: reason, Base: base, Fresh: fresh}
		return nil
	}
	switch action {
	case dispositionPass:
		// A disposition hold left from an earlier scan ends here, in the
		// recording transaction; the lane and readiness checks may hold
		// the issue again for their own reason.
		err = store.ReleaseDispositionHold(ctx, tx, repository, issue)
	case dispositionWait:
		err = holdOn(store.LaneHoldDispositionPending, snapshot.BaseSHA)
	case dispositionRequest:
		if _, err = store.RequestDisposition(ctx, tx, store.DispositionRequest{Repository: repository, Issue: issue, ContentRevision: snapshot.Revision,
			BodySHA256: bodySHA256(snapshot.Issue.Body), BaseRevision: snapshot.BaseSHA, AuthorityRevision: snapshot.AuthorityRevision}); err == nil {
			err = holdOn(store.LaneHoldDispositionPending, snapshot.BaseSHA)
		}
	case dispositionHoldPending:
		if err = store.ObserveDisposition(ctx, tx, row.DispositionKey, row.State, snapshot.BaseSHA); err == nil {
			base := row.BaseRevision
			if row.State == store.DispositionPending {
				base = snapshot.BaseSHA
			}
			err = holdOn(store.LaneHoldDispositionPending, base)
		}
	case dispositionSettle:
		if _, err = store.SettleNotAffected(ctx, tx, row.DispositionKey); err == nil {
			out.released = store.DispositionNotAffected
			err = holdOn(store.LaneHoldNotAffected, row.BaseRevision)
		}
	case dispositionHoldTerminal:
		err = holdOn(store.LaneHoldNotAffected, row.BaseRevision)
	case dispositionRelease:
		if err = store.ReleaseDisposition(ctx, tx, row.DispositionKey, row.State, reason); err == nil {
			out.released = reason
			err = store.ReleaseIssueHold(ctx, tx, repository, issue)
		}
	}
	if err != nil {
		return unavailable()
	}
	if _, err := tx.ExecContext(ctx, `RELEASE SAVEPOINT intake_disposition_gate`); err != nil {
		return dispositionOutcome{}, err
	}
	return out, nil
}

// supersedeRefused supersedes the open disposition rows of an issue whose
// held revision admission refused, in the transaction that releases its
// hold: a refused issue is never decided. It runs under a savepoint and
// reports nothing when it cannot run (a schema older than 0102 has no rows).
func supersedeRefused(ctx context.Context, tx *sql.Tx, repository string, issue int) error {
	if _, err := tx.ExecContext(ctx, `SAVEPOINT intake_disposition_refused`); err != nil {
		return err
	}
	if _, err := store.SupersedeDispositions(ctx, tx, repository, issue, "", store.SupersededAdmission); err != nil {
		_, rollbackErr := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT intake_disposition_refused`)
		return rollbackErr
	}
	_, err := tx.ExecContext(ctx, `RELEASE SAVEPOINT intake_disposition_refused`)
	return err
}
