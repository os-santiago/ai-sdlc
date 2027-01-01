package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"
)

// The approval gate before the production patch (0065,
// docs/operations/delivery-controller.md#approval-gate). With the
// installation's gate on, a run that released its image records an approval
// effect (intent: the released image) at stage deploy under its live claim
// and parks as awaiting-approval, holding no claim. An operator's approval is
// one immutable delivery_approvals row; ResumeDelivery then claims the run
// again and the controller patches. A hold no approval answers before the
// deadline is claimed the same way and stopped safely (approval-expired).

// MinApprovalTimeout and MaxApprovalTimeout bound the approval deadline.
const (
	MinApprovalTimeout = time.Minute
	MaxApprovalTimeout = 7 * 24 * time.Hour
)

func validApprovalTimeout(d time.Duration) bool {
	return d >= MinApprovalTimeout && d <= MaxApprovalTimeout
}

// newerRunOf is the condition, over a delivery_runs row aliased a, of a
// newer run of its module that entered the queue (the condition
// EnqueueDelivery supersedes by): it carries the row's change, so the row must
// never patch after it.
func newerRunOf(a string) string {
	return `EXISTS(SELECT 1 FROM delivery_runs n WHERE n.repository=` + a + `.repository AND n.module=` + a + `.module AND n.merged_at>` + a + `.merged_at
 AND (n.state<>'stopped' OR n.claim_token IS NOT NULL OR n.reason='superseded'))`
}

var newerRun = newerRunOf("r")

// supersedeHeld stops, as superseded, every run held for approval whose
// module has a newer run that entered the queue. EnqueueDelivery supersedes a
// held run when the newer merge is recorded; a run that was still claimed
// then (building) parks afterwards, so the claim and the resume of a held run
// sweep again.
func supersedeHeld(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `UPDATE delivery_runs r SET state='stopped',reason='superseded',finished_at=clock_timestamp(),updated_at=clock_timestamp()
 WHERE r.state='awaiting-approval' AND `+newerRun)
	return err
}

// HoldDelivery parks the live run, at stage deploy with a succeeded release
// and an open approval effect, as awaiting-approval: the claim (token and
// lease) is released, so the run survives a restart and the controller's
// single delivery loop is free for other modules. The journal's lifecycle
// function refuses any other hold.
func (db *DB) HoldDelivery(ctx context.Context, run *DeliveryRun) error {
	if run == nil || run.Stage != StageDeploy {
		return ErrDelivery
	}
	return sanitize(db.deliveryTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := live(ctx, tx, run); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE delivery_runs SET state='awaiting-approval',claim_token=NULL,claim_until=NULL,updated_at=clock_timestamp() WHERE id=$1`, run.ID); err != nil {
			return err
		}
		run.State, run.Token, run.ClaimUntil = DeliveryAwaitingApproval, "", time.Time{}
		return nil
	}))
}

// ResumeDelivery claims, exactly once, the oldest approval-held run that an
// operator approved or whose hold started at least timeout ago, unless its
// module has another claimed run or a blocking quarantine. The run returns
// claimed under a fresh token at stage deploy, with Approval set
// (ApprovalApproved, or ApprovalExpired when no approval was recorded) and
// Image, the released image its hold names.
func (db *DB) ResumeDelivery(ctx context.Context, lease, timeout time.Duration) (DeliveryRun, bool, error) {
	if !validLease(lease) || !validApprovalTimeout(timeout) {
		return DeliveryRun{}, false, ErrDelivery
	}
	var run DeliveryRun
	found := false
	err := db.deliveryTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := supersedeHeld(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `SAVEPOINT claim`); err != nil {
			return err
		}
		var approved bool
		row := tx.QueryRowContext(ctx, `UPDATE delivery_runs SET state='claimed',claim_token=$1,claim_until=clock_timestamp()+make_interval(secs=>$2),updated_at=clock_timestamp()
 WHERE id=(SELECT q.id FROM delivery_runs q JOIN delivery_effects a ON a.run_id=q.id AND a.kind='approval' AND a.outcome=''
   WHERE q.state='awaiting-approval' AND NOT `+newerRunOf("q")+`
   AND (EXISTS(SELECT 1 FROM delivery_approvals p WHERE p.run_id=q.id) OR a.created_at+make_interval(secs=>$3)<=clock_timestamp())
   AND NOT EXISTS(SELECT 1 FROM delivery_runs c WHERE c.repository=q.repository AND c.module=q.module AND c.state='claimed')
   AND NOT EXISTS(SELECT 1 FROM delivery_runs b WHERE b.repository=q.repository AND b.module=q.module AND `+blockingQuarantine+`)
   ORDER BY q.merged_at,q.id LIMIT 1 FOR UPDATE OF q SKIP LOCKED) AND state='awaiting-approval'
 RETURNING id,merge_id,module,repository,issue_number,source_sha,merge_record_sha256,merged_at,state,stage,reason,cause,claim_token::text,claim_until,
 (SELECT a.image FROM delivery_effects a WHERE a.run_id=delivery_runs.id AND a.kind='approval'),
 EXISTS(SELECT 1 FROM delivery_approvals p WHERE p.run_id=delivery_runs.id)`,
			NewID(), lease.Seconds(), timeout.Seconds())
		err := row.Scan(&run.ID, &run.MergeID, &run.Module, &run.Repository, &run.IssueNumber, &run.SourceSHA, &run.MergeRecordSHA256, &run.MergedAt,
			&run.State, &run.Stage, &run.Reason, &run.Cause, &run.Token, &run.ClaimUntil, &run.Image, &approved)
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			_, err = tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT claim`)
			return err
		}
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		run.Approval = ApprovalExpired
		if approved {
			run.Approval = ApprovalApproved
		}
		found = true
		return nil
	})
	if err != nil {
		return DeliveryRun{}, false, ErrDelivery
	}
	run.MergedAt, run.ClaimUntil = run.MergedAt.UTC(), run.ClaimUntil.UTC()
	return run, found, nil
}

// maxDeliveryApprovals bounds one read of approval holds.
const maxDeliveryApprovals = 100

// DeliveryApprovalHold is one run held for approval.
type DeliveryApprovalHold struct {
	RunID, MergeID, Module string
	IssueNumber            int
	SourceSHA, Image       string
	// Since is the hold start (the approval effect's database time).
	Since time.Time
	// ApprovedAt is set once an operator approved it (the next poll
	// resumes it).
	ApprovedAt *time.Time
}

// DeliveryApprovals lists the runs of repository held for approval, oldest
// merge first, at most maxDeliveryApprovals. Read-only.
func (db *DB) DeliveryApprovals(ctx context.Context, repository string) ([]DeliveryApprovalHold, error) {
	if !deliveryRepo.MatchString(repository) {
		return nil, ErrDelivery
	}
	var out []DeliveryApprovalHold
	err := db.deliveryTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT r.id,r.merge_id,r.module,r.issue_number,r.source_sha,a.image,a.created_at,p.approved_at
 FROM delivery_runs r JOIN delivery_effects a ON a.run_id=r.id AND a.kind='approval' LEFT JOIN delivery_approvals p ON p.run_id=r.id
 WHERE r.repository=$1 AND r.state='awaiting-approval' ORDER BY r.merged_at,r.id LIMIT $2`, repository, maxDeliveryApprovals)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var h DeliveryApprovalHold
			var approved sql.NullTime
			if err := rows.Scan(&h.RunID, &h.MergeID, &h.Module, &h.IssueNumber, &h.SourceSHA, &h.Image, &h.Since, &approved); err != nil {
				return err
			}
			h.Since, h.ApprovedAt = h.Since.UTC(), timePtr(approved)
			out = append(out, h)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, ErrDelivery
	}
	return out, nil
}

// DeliveryApproval is the recorded approval of one held run.
type DeliveryApproval struct {
	RunID, Repository, Module, Image string
	// Recorded is false when the run was already approved: the approval is
	// idempotent and the first one stands (actor, note and time).
	Recorded   bool
	ApprovedAt time.Time
}

// ApproveDelivery records an operator's approval of one held run: who
// approved it and why, for the released image its hold names, at the
// database time. Approving a run twice records nothing more (Recorded false,
// whatever the run's state since); a run that is not held for approval is
// refused with ErrDeliveryNotAwaitingApproval, and a hold that started at
// least timeout ago (the controller's deadline) with
// ErrDeliveryApprovalExpired, and a run whose module has a newer run that
// entered the queue with ErrDeliveryNewerRun. Only a run of repository (the
// installed scope) is approved.
func (db *DB) ApproveDelivery(ctx context.Context, repository, runID, actor, note string, timeout time.Duration) (DeliveryApproval, error) {
	if !deliveryRepo.MatchString(repository) || !deliveryRunID.MatchString(runID) || !deliveryActor.MatchString(actor) || len(note) > 500 || !utf8.ValidString(note) || !deliveryNote.MatchString(note) ||
		!validApprovalTimeout(timeout) {
		return DeliveryApproval{}, ErrDelivery
	}
	out := DeliveryApproval{RunID: runID}
	err := db.deliveryTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		existing := func() error {
			return tx.QueryRowContext(ctx, `SELECT p.image,p.approved_at,r.repository,r.module FROM delivery_approvals p JOIN delivery_runs r ON r.id=p.run_id WHERE p.run_id=$1 AND r.repository=$2`,
				runID, repository).Scan(&out.Image, &out.ApprovedAt, &out.Repository, &out.Module)
		}
		err := existing()
		if err == nil {
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		// Lock the held run: a concurrent resume (approved or expired)
		// either waits for this approval or has already claimed the run.
		var state string
		var image sql.NullString
		var expired sql.NullBool
		var newer bool
		err = tx.QueryRowContext(ctx, `SELECT r.state,r.repository,r.module,a.image,a.created_at+make_interval(secs=>$2)<=clock_timestamp(),`+newerRun+`
 FROM delivery_runs r LEFT JOIN delivery_effects a ON a.run_id=r.id AND a.kind='approval' AND a.outcome=''
 WHERE r.id=$1 AND r.repository=$3 AND r.state='awaiting-approval' FOR UPDATE OF r`,
			runID, timeout.Seconds(), repository).Scan(&state, &out.Repository, &out.Module, &image, &expired, &newer)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && !image.Valid) {
			return ErrDeliveryNotAwaitingApproval
		}
		if err != nil {
			return err
		}
		if newer {
			return ErrDeliveryNewerRun
		}
		if expired.Bool {
			return ErrDeliveryApprovalExpired
		}
		out.Image = image.String
		err = tx.QueryRowContext(ctx, `INSERT INTO delivery_approvals(run_id,image,actor,note) VALUES($1,$2,$3,$4) ON CONFLICT (run_id) DO NOTHING RETURNING approved_at`,
			runID, out.Image, actor, note).Scan(&out.ApprovedAt)
		switch {
		case err == nil:
			out.Recorded = true
			return nil
		case errors.Is(err, sql.ErrNoRows):
			return existing()
		default:
			return err
		}
	})
	if errors.Is(err, ErrDeliveryNotAwaitingApproval) || errors.Is(err, ErrDeliveryApprovalExpired) || errors.Is(err, ErrDeliveryNewerRun) {
		return DeliveryApproval{}, err
	}
	if err != nil {
		return DeliveryApproval{}, ErrDelivery
	}
	out.ApprovedAt = out.ApprovedAt.UTC()
	return out, nil
}
