package store

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"
)

// Repository quiescence (issue #1642, epic #1639): the one definition of a
// repository that has no work in flight. The drain of an audited rotation
// polls it (migrator inspect-repository-quiescence, tools/
// install_repository_drain.py) and DisconnectRepository refuses while it is
// busy, so both read the same classes with the same predicates.

// RepositoryQuiescence counts, for one repository, every class of work that
// can still produce an effect on it (a pod, a forge write, a signed message
// or a stage row). Busy reports whether any of them is non-zero.
// AwaitingMerge is a separate class: publications whose pull request is open
// and may still merge. A drain either waits for them or parks them
// explicitly; it holds no claim and no pod.
//
// Every value is a count. The report never carries a payload, an
// identifier, a branch or a pull request number.
type RepositoryQuiescence struct {
	// Unpublished rows of the plain outbox whose payload, aggregate or work
	// item names the repository.
	Outbox int `json:"outbox"`
	// Signed messages for the repository the relay has neither delivered
	// nor exhausted.
	AuthorizedOutbox int `json:"authorizedOutbox"`
	// Generations that are queued or claimed.
	Executions int `json:"executions"`
	// Verifications, reviews and publications that are queued or claimed.
	Verifications int `json:"verifications"`
	Reviews       int `json:"reviews"`
	Publications  int `json:"publications"`
	// Merge requests that are queued or claimed.
	Merges int `json:"merges"`
	// Delivery runs that are queued or claimed.
	DeliveryRuns int `json:"deliveryRuns"`
	// Build, provenance, promotion and deployment requests that are queued
	// or claimed, reached from the repository's merges.
	DeliveryRequests int `json:"deliveryRequests"`
	// Terminal requests that are queued or claimed.
	TerminalRequests int `json:"terminalRequests"`
	// Supersession intents (a supersession may be mid-send).
	StrandingIntents int `json:"strandingIntents"`
	// Retired branches whose deletion is still pending.
	RetiredBranchDeletions int `json:"retiredBranchDeletions"`
	// Merge and publication effects begun and neither acknowledged nor
	// known unsent: the forge may hold an effect no row records yet.
	UncertainEffects int `json:"uncertainEffects"`
	// External review rounds still planned.
	ExternalReviewRounds int `json:"externalReviewRounds"`
	// External review replies or resolutions in intent (possibly mid-send).
	ExternalReviewReplies int `json:"externalReviewReplies"`
	// Stop, admission and readiness feedback comments pending (the sender
	// can still post them) or in intent (possibly mid-send).
	FeedbackIntents int `json:"feedbackIntents"`
	// Verification handoffs sent with no verification request yet, while
	// the generation is unexpired: a request can still appear.
	VerificationHandoffs int `json:"verificationHandoffs"`
	// Unexpired results a stage reconciler can still hand on: a captured
	// candidate with no verification handoff, a passed verification with no
	// review, a passed review of a running work item with no publication
	// handoff, and a publication handoff with no publication request yet.
	PendingHandoffs int `json:"pendingHandoffs"`
	// Ended generations, verifications and reviews whose pods and
	// configuration are still to be cleaned up (cleanup pending).
	Cleanups int `json:"cleanups"`
	// Work items with an open publication awaiting merge.
	AwaitingMerge int `json:"awaitingMerge"`
}

// repositoryQuiescenceClasses names every class in report order with its
// field, AwaitingMerge last. Summary and Busy read only this list.
func (q *RepositoryQuiescence) classes() []struct {
	name  string
	count *int
} {
	return []struct {
		name  string
		count *int
	}{
		{"outbox", &q.Outbox}, {"authorizedOutbox", &q.AuthorizedOutbox}, {"executions", &q.Executions},
		{"verifications", &q.Verifications}, {"reviews", &q.Reviews}, {"publications", &q.Publications},
		{"merges", &q.Merges}, {"deliveryRuns", &q.DeliveryRuns}, {"deliveryRequests", &q.DeliveryRequests},
		{"terminalRequests", &q.TerminalRequests}, {"strandingIntents", &q.StrandingIntents},
		{"retiredBranchDeletions", &q.RetiredBranchDeletions}, {"uncertainEffects", &q.UncertainEffects},
		{"externalReviewRounds", &q.ExternalReviewRounds}, {"externalReviewReplies", &q.ExternalReviewReplies},
		{"feedbackIntents", &q.FeedbackIntents}, {"verificationHandoffs", &q.VerificationHandoffs},
		{"pendingHandoffs", &q.PendingHandoffs}, {"cleanups", &q.Cleanups}, {"awaitingMerge", &q.AwaitingMerge},
	}
}

// Busy reports work in flight: any class except AwaitingMerge.
func (q RepositoryQuiescence) Busy() bool {
	for _, c := range q.classes() {
		if c.name != "awaitingMerge" && *c.count != 0 {
			return true
		}
	}
	return false
}

// Quiescent reports that nothing is in flight and, unless parkAwaitingMerge
// is set, that no publication awaits merge.
func (q RepositoryQuiescence) Quiescent(parkAwaitingMerge bool) bool {
	return !q.Busy() && (parkAwaitingMerge || q.AwaitingMerge == 0)
}

// Summary names every non-zero class with its count ("executions=1
// feedbackIntents=2"), in report order, or "none".
func (q RepositoryQuiescence) Summary() string {
	var parts []string
	for _, c := range q.classes() {
		if *c.count != 0 {
			parts = append(parts, c.name+"="+strconv.Itoa(*c.count))
		}
	}
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, " ")
}

// RepositoryBusyError is the refusal of a disconnect while the repository
// has work in flight. It names the counts and nothing else; errors.Is
// matches ErrRepositoryBusy.
type RepositoryBusyError struct{ Counts RepositoryQuiescence }

func (e RepositoryBusyError) Error() string {
	return ErrRepositoryBusy.Error() + ": " + e.Counts.Summary()
}

func (e RepositoryBusyError) Is(target error) bool { return target == ErrRepositoryBusy }

// ErrRepositoryQuiescence never carries driver errors or row contents.
var ErrRepositoryQuiescence = errors.New("repository quiescence inspection refused")

// repositoryQuiescenceTables is every table the quiescence query reads.
// DisconnectRepository locks them all in SHARE mode before it reads, so a
// writer (a handoff, a claim, an intent) either committed before the
// check, which then sees it, or waits for the disconnect to commit.
var repositoryQuiescenceTables = []string{
	"outbox", "authorized_outbox", "plans", "work_items", "execution_requests", "execution_lifecycles", "verification_requests",
	"verification_handoffs", "review_runs", "publication_handoffs", "publication_requests", "merge_requests", "merge_effects",
	"publication_effects", "delivery_runs", "build_requests", "provenance_requests", "promotion_requests",
	"deployment_requests", "terminal_requests", "merge_strandings", "external_review_rounds",
	"external_review_replies", "stop_feedback", "admission_feedback", "readiness_feedback",
}

// repositoryQuiescenceQuery counts every class for the repository $1 in one
// statement (one snapshot). A row belongs to the repository through its
// generation (execution_requests.repository), as the stranding journal's
// selection does, or through its own repository column where it has one.
const repositoryQuiescenceQuery = `WITH
 gen AS (SELECT id,work_item_uuid,expires_at,state FROM public.execution_requests WHERE repository=$1),
 pub AS (SELECT p.id,p.state FROM public.publication_requests p WHERE p.candidate_id IN (SELECT id FROM gen)),
 mrg AS (SELECT m.id,m.state FROM public.merge_requests m WHERE m.publication_id IN (SELECT id FROM pub)),
 bld AS (SELECT b.id,b.state FROM public.build_requests b WHERE b.merge_id IN (SELECT id FROM mrg)),
 prv AS (SELECT v.id,v.state FROM public.provenance_requests v WHERE v.build_id IN (SELECT id FROM bld)),
 prm AS (SELECT r.id,r.state FROM public.promotion_requests r WHERE r.provenance_id IN (SELECT id FROM prv)),
 dep AS (SELECT d.id,d.state FROM public.deployment_requests d WHERE d.promotion_id IN (SELECT id FROM prm))
SELECT
 (SELECT count(*) FROM public.outbox o WHERE o.published_at IS NULL AND (
   (jsonb_typeof(o.payload)='object' AND o.payload->>'repository'=$1)
   OR left(o.aggregate_id,length($1)+1)=$1||'#'
   OR o.aggregate_id IN (SELECT w.uuid::text FROM public.work_items w JOIN public.plans l ON l.id=w.plan_id WHERE l.repository=$1))),
 (SELECT count(*) FROM public.authorized_outbox a WHERE a.published_at IS NULL AND NOT a.exhausted AND a.receipt->>'repository'=$1),
 (SELECT count(*) FROM gen WHERE gen.state IN ('queued','claimed')),
 (SELECT count(*) FROM public.verification_requests v WHERE v.candidate_id IN (SELECT id FROM gen) AND v.state IN ('queued','claimed')),
 (SELECT count(*) FROM public.review_runs r WHERE r.candidate_id IN (SELECT id FROM gen) AND r.state IN ('queued','claimed')),
 (SELECT count(*) FROM pub WHERE pub.state IN ('queued','claimed')),
 (SELECT count(*) FROM mrg WHERE mrg.state IN ('queued','claimed')),
 (SELECT count(*) FROM public.delivery_runs d WHERE d.repository=$1 AND d.state IN ('queued','claimed')),
 (SELECT count(*) FROM (SELECT state FROM bld UNION ALL SELECT state FROM prv UNION ALL SELECT state FROM prm UNION ALL SELECT state FROM dep) q
   WHERE q.state IN ('queued','claimed')),
 (SELECT count(*) FROM public.terminal_requests t WHERE t.deployment_id IN (SELECT id FROM dep) AND t.state IN ('queued','claimed')),
 (SELECT count(*) FROM public.merge_strandings s WHERE s.repository=$1 AND s.state='intent'),
 (SELECT count(*) FROM public.merge_strandings s WHERE s.repository=$1 AND s.branch_state='pending'),
 (SELECT count(*) FROM public.merge_effects f WHERE f.request_id IN (SELECT id FROM mrg) AND f.completed_at IS NULL AND f.not_sent_at IS NULL)
  + (SELECT count(*) FROM public.publication_effects f WHERE f.request_id IN (SELECT id FROM pub) AND f.completed_at IS NULL AND f.not_sent_at IS NULL),
 (SELECT count(*) FROM public.external_review_rounds x WHERE x.publication_id IN (SELECT id FROM pub) AND x.state='planned'),
 (SELECT count(*) FROM public.external_review_replies x WHERE x.publication_id IN (SELECT id FROM pub) AND (x.state='intent' OR x.resolve_state='intent')),
 (SELECT count(*) FROM public.stop_feedback s WHERE s.repository=$1 AND s.state IN ('pending','intent'))
  + (SELECT count(*) FROM public.admission_feedback s WHERE s.repository=$1 AND s.state IN ('pending','intent'))
  + (SELECT count(*) FROM public.readiness_feedback s WHERE s.repository=$1 AND s.state IN ('pending','intent')),
 (SELECT count(*) FROM public.verification_handoffs h JOIN gen ON gen.id=h.candidate_id
   WHERE h.state='sent' AND gen.expires_at>clock_timestamp() AND NOT EXISTS(SELECT 1 FROM public.verification_requests v WHERE v.candidate_id=h.candidate_id)),
 (SELECT count(*) FROM public.execution_lifecycles l JOIN gen ON gen.id=l.request_id
   WHERE l.phase='candidate-captured' AND l.cleanup_state='complete' AND gen.expires_at>clock_timestamp()
    AND NOT EXISTS(SELECT 1 FROM public.verification_handoffs h WHERE h.candidate_id=l.request_id))
  + (SELECT count(*) FROM public.verification_requests v WHERE v.candidate_id IN (SELECT id FROM gen)
   AND v.state='passed' AND v.cleanup_state='complete' AND v.expires_at>clock_timestamp()
   AND NOT EXISTS(SELECT 1 FROM public.review_runs r WHERE r.verification_id=v.id))
  + (SELECT count(*) FROM public.review_runs r JOIN public.work_items w ON w.uuid=r.work_item_uuid WHERE r.candidate_id IN (SELECT id FROM gen)
   AND r.state='passed' AND r.cleanup_state='complete' AND r.expires_at>clock_timestamp() AND w.status='running'
   AND NOT EXISTS(SELECT 1 FROM public.publication_handoffs p WHERE p.review_id=r.id))
  + (SELECT count(*) FROM public.publication_handoffs p JOIN public.review_runs r ON r.id=p.review_id WHERE r.candidate_id IN (SELECT id FROM gen)
   AND r.expires_at>clock_timestamp() AND NOT EXISTS(SELECT 1 FROM public.publication_requests q WHERE q.review_id=p.review_id)),
 (SELECT count(*) FROM public.execution_lifecycles l JOIN gen ON gen.id=l.request_id WHERE gen.state='stopped' AND l.cleanup_state='pending')
  + (SELECT count(*) FROM public.verification_requests v WHERE v.candidate_id IN (SELECT id FROM gen) AND v.state IN ('passed','failed') AND v.cleanup_state='pending')
  + (SELECT count(*) FROM public.review_runs r WHERE r.candidate_id IN (SELECT id FROM gen) AND r.state IN ('passed','failed') AND r.cleanup_state='pending'),
 (SELECT count(DISTINCT g.work_item_uuid) FROM public.publication_requests p JOIN gen g ON g.id=p.candidate_id JOIN public.work_items w ON w.uuid=g.work_item_uuid
   WHERE p.state='published' AND w.status='running'
    AND NOT EXISTS(SELECT 1 FROM public.merge_strandings s WHERE s.publication_id=p.id AND s.state IN ('superseded','merged'))
    AND NOT EXISTS(SELECT 1 FROM public.merge_requests m JOIN public.publication_requests mp ON mp.id=m.publication_id JOIN gen mg ON mg.id=mp.candidate_id
     WHERE mg.work_item_uuid=g.work_item_uuid AND m.state='merged'))`

// repositoryQuiescence reads every class for repository in q's transaction.
func repositoryQuiescence(ctx context.Context, q Querier, repository string) (RepositoryQuiescence, error) {
	var out RepositoryQuiescence
	classes := out.classes()
	dest := make([]any, len(classes))
	for i, c := range classes {
		dest[i] = c.count
	}
	if err := q.QueryRowContext(ctx, repositoryQuiescenceQuery, repository).Scan(dest...); err != nil {
		return RepositoryQuiescence{}, ErrRepositoryQuiescence
	}
	return out, nil
}

// InspectRepositoryQuiescence reports repository's quiescence. It runs as the
// installation's maintenance identity (a superuser or BYPASSRLS owner on a
// primary, with row security off so no role reads a filtered view) in a
// read-only transaction, holding the maintenance advisory lock shared: it
// waits for no migration, upgrade fence or disconnect, and is refused while
// one holds the lock. It writes nothing.
func (db *DB) InspectRepositoryQuiescence(ctx context.Context, repository string) (RepositoryQuiescence, error) {
	if db == nil || db.Pool == nil || !laneRepository.MatchString(repository) {
		return RepositoryQuiescence{}, ErrRepositoryQuiescence
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var out RepositoryQuiescence
	err := db.WithTx(ctx, func(tx *sql.Tx) error {
		for _, statement := range []string{`SET TRANSACTION READ ONLY`, `SET LOCAL statement_timeout='5000ms'`, `SET LOCAL lock_timeout='2000ms'`, `SET LOCAL row_security=off`} {
			if _, err := tx.ExecContext(ctx, statement); err != nil {
				return ErrRepositoryQuiescence
			}
		}
		var maintenance bool
		if err := tx.QueryRowContext(ctx, `SELECT NOT pg_is_in_recovery()
 AND EXISTS(SELECT 1 FROM pg_roles WHERE rolname=current_user AND (rolsuper OR rolbypassrls))
 AND pg_try_advisory_xact_lock_shared(73421019)`).Scan(&maintenance); err != nil || !maintenance {
			return ErrRepositoryQuiescence
		}
		var err error
		out, err = repositoryQuiescence(ctx, tx, repository)
		return err
	})
	if err != nil {
		return RepositoryQuiescence{}, ErrRepositoryQuiescence
	}
	return out, nil
}
