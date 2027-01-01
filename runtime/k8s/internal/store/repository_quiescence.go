package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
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
	// Supersession intents younger than SupersessionIntentAge (a
	// supersession may be mid-send; an older one is only ever recorded
	// uncertain).
	StrandingIntents int `json:"strandingIntents"`
	// Retired branches whose deletion is still pending and younger than
	// RetiredBranchAge (an older one is abandoned and never sent).
	RetiredBranchDeletions int `json:"retiredBranchDeletions"`
	// Merge and publication effects begun and neither acknowledged nor
	// known unsent: the forge may hold an effect no row records yet.
	UncertainEffects int `json:"uncertainEffects"`
	// External review rounds still planned and before their deadline (no
	// repair is derived or pushed for a round past it; an effect already
	// begun is counted as an uncertain effect).
	ExternalReviewRounds int `json:"externalReviewRounds"`
	// External review replies or resolutions in intent and younger than
	// ExternalReviewIntentAge (possibly mid-send; an older one is only ever
	// recorded uncertain).
	ExternalReviewReplies int `json:"externalReviewReplies"`
	// Stop comments, superseding notes, admission and readiness feedback
	// comments in intent and younger than their intent age (possibly
	// mid-send), or pending and younger than their pending age (the sender
	// can still post them). Past either age a row can produce no effect: an
	// older pending row is only ever superseded, and an older intent is only
	// ever recorded uncertain (see repositoryQuiescenceQuery). A disabled or
	// removed sender therefore cannot hold a drain or a disconnect past them.
	FeedbackIntents int `json:"feedbackIntents"`
	// Verification handoffs sent with no verification request yet, while
	// the generation is unexpired: a request can still appear.
	VerificationHandoffs int `json:"verificationHandoffs"`
	// Unexpired results a stage reconciler can still hand on: a captured
	// candidate with no verification handoff, a passed verification with no
	// review, a passed review of a running work item with no publication
	// handoff, and a publication handoff with no publication request yet.
	PendingHandoffs int `json:"pendingHandoffs"`
	// Repairs the verifier still has to act on: a request-changes review
	// with no review repair handoff and a comparison-failed verification
	// refusal with no verification repair handoff (counted even after the
	// original expired: the reader then records an expired decision), and a
	// repair decision with no stop and, when forwarded, no child execution
	// request yet (the derivation or the rejected-stop reader still acts).
	PendingRepairs int `json:"pendingRepairs"`
	// Release-chain steps still to take for a running work item whose issue
	// intake observation is fresh enough for the stage selectors (at most
	// the 300 s issue age bound): merged with no build request, built with
	// no provenance request, verified with no promotion request, planned
	// with no deployment request, deployed with no terminal request; and a
	// completed terminal request with no production handoff.
	ReleaseHandoffs int `json:"releaseHandoffs"`
	// Ended generations, verifications and reviews whose pods and
	// configuration are still to be cleaned up (cleanup pending); a failed
	// or built build holding a slot with no build cleanup; and a sent
	// deployment browser pod with no evidence and no browser cleanup.
	Cleanups int `json:"cleanups"`
	// Work items with an open publication awaiting merge: published, no
	// merge, no terminal merge failure and merge attempts left, as the intake
	// lanes count it.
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
		{"pendingHandoffs", &q.PendingHandoffs}, {"pendingRepairs", &q.PendingRepairs},
		{"releaseHandoffs", &q.ReleaseHandoffs}, {"cleanups", &q.Cleanups}, {"awaitingMerge", &q.AwaitingMerge},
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

// ErrRepositoryQuiescence never carries driver errors or row contents. It
// may be transient (a migration or disconnect holds the maintenance lock,
// the database is unreachable).
var ErrRepositoryQuiescence = errors.New("repository quiescence inspection refused")

// Reason classes of a refused quiescence inspection (issue #1686). They are
// a fixed vocabulary: the migrator ends its refusal with one, and the
// installer maps it to a fixed text. No driver error, connection or row
// content ever travels with them.
const (
	// QuiescenceReasonLockBusy: the maintenance advisory lock (73421019) was
	// not granted shared, because a migration (store.Migrate), an upgrade
	// fence or a repository connection change holds it exclusively.
	QuiescenceReasonLockBusy = "maintenance-lock-busy"
	// QuiescenceReasonStatementTimeout: a bounded wait expired (the
	// statement or lock timeout, or the inspection's deadline).
	QuiescenceReasonStatementTimeout = "statement-timeout"
	// QuiescenceReasonConnectionFailed: the database could not be reached or
	// the connection broke.
	QuiescenceReasonConnectionFailed = "connection-failed"
	// QuiescenceReasonInvalidRequest: the request (or the repository name)
	// is malformed. Retrying it cannot help.
	QuiescenceReasonInvalidRequest = "invalid-request"
	// QuiescenceReasonQueryFailed: the server or the driver refused the
	// statement for any other reason.
	QuiescenceReasonQueryFailed = "query-failed"
)

// RepositoryQuiescenceRefusal is ErrRepositoryQuiescence with its reason
// class. errors.Is(err, ErrRepositoryQuiescence) holds for it.
type RepositoryQuiescenceRefusal struct{ Reason string }

func (e RepositoryQuiescenceRefusal) Error() string {
	return ErrRepositoryQuiescence.Error() + ": " + e.Reason
}

func (e RepositoryQuiescenceRefusal) Is(target error) bool { return target == ErrRepositoryQuiescence }

// QuiescenceRefusalReason is the reason class of an inspection error: one of
// the QuiescenceReason constants, never text taken from the error.
func QuiescenceRefusalReason(err error) string {
	var refusal RepositoryQuiescenceRefusal
	if errors.As(err, &refusal) {
		switch refusal.Reason {
		case QuiescenceReasonLockBusy, QuiescenceReasonStatementTimeout, QuiescenceReasonConnectionFailed,
			QuiescenceReasonInvalidRequest, QuiescenceReasonQueryFailed:
			return refusal.Reason
		}
		return QuiescenceReasonQueryFailed
	}
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		switch {
		// query_canceled (statement_timeout) and lock_not_available
		// (lock_timeout).
		case pg.Code == "57014" || pg.Code == "55P03":
			return QuiescenceReasonStatementTimeout
		// connection_exception and the shutdown classes.
		case strings.HasPrefix(pg.Code, "08") || pg.Code == "57P01" || pg.Code == "57P02" || pg.Code == "57P03":
			return QuiescenceReasonConnectionFailed
		}
		return QuiescenceReasonQueryFailed
	}
	if errors.Is(err, context.DeadlineExceeded) || pgconn.Timeout(err) {
		return QuiescenceReasonStatementTimeout
	}
	var network net.Error
	var connect *pgconn.ConnectError
	if errors.Is(err, driver.ErrBadConn) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, sql.ErrConnDone) || errors.As(err, &network) || errors.As(err, &connect) {
		return QuiescenceReasonConnectionFailed
	}
	return QuiescenceReasonQueryFailed
}

// quiescenceRefusal classifies err as a RepositoryQuiescenceRefusal.
func quiescenceRefusal(err error) error {
	return RepositoryQuiescenceRefusal{Reason: QuiescenceRefusalReason(err)}
}

// ErrRepositoryMaintenanceIdentity refuses an inspection by an identity
// that can never inspect: not a superuser or BYPASSRLS owner, or connected
// to a standby. Retrying cannot help; a drain stops at once.
var ErrRepositoryMaintenanceIdentity = errors.New("repository quiescence inspection refused: not the maintenance identity on a primary")

// repositoryQuiescenceTables is every table the quiescence query reads.
// DisconnectRepository locks them all in SHARE mode before it reads, so a
// writer (a handoff, a claim, an intent) either committed before the
// check, which then sees it, or waits for the disconnect to commit.
var repositoryQuiescenceTables = []string{
	"outbox", "authorized_outbox", "plans", "work_items", "execution_requests", "execution_lifecycles", "verification_requests",
	"verification_handoffs", "verification_refusals", "verification_repair_handoffs", "review_runs", "review_feedback",
	"review_repair_handoffs", "external_repair_executions", "publication_handoffs", "publication_requests", "merge_requests",
	"merge_effects", "publication_effects", "delivery_runs", "build_requests", "provenance_requests", "promotion_requests",
	"deployment_requests", "terminal_requests", "production_handoffs", "merge_strandings", "external_review_rounds",
	"external_review_replies", "stop_feedback", "admission_feedback", "readiness_feedback", "intake_heads", "intake_observations",
	"model_budgets", "execution_repairs", "review_repair_stops", "verification_repair_stops", "build_slots", "build_cleanups",
	"deployment_browser_intents", "deployment_browser_pods", "deployment_browser_evidence", "deployment_browser_cleanups",
}

// releaseObservationWindow is the widest issue age a release stage selector
// admits (the reviewed build desired state bounds issueMaxAgeSeconds to
// 30..300 s): an older intake observation lets no release step run, so a
// paused intake ends the class within it.
const releaseObservationWindow = "300 seconds"

func seconds(d time.Duration) string { return strconv.FormatInt(int64(d/time.Second), 10) + " seconds" }

// repositoryQuiescenceQuery counts every class for the repository $1 in one
// statement (one snapshot). A row belongs to the repository through its
// generation (execution_requests.repository), as the stranding journal's
// selection does, or through its own repository column where it has one.
//
// The feedback intent age rule (issue #1756) is the one rule for how old a
// feedback intent may be and still count as work in flight: a stop comment
// or superseding note intent counts while it started within
// StopFeedbackIntentAge, an admission feedback intent within
// AdmissionFeedbackIntentAge and a readiness feedback intent within
// ReadinessFeedbackIntentAge. An intent exactly at its age no longer counts,
// the same instant its sweep records it uncertain (started_at <= now - age)
// and the configuration upgrade fence stops counting it.
//
// Why quiescence ignores a stale intent rather than the disconnect aging it:
//   - safety: a send is bounded by its sender's 30-second step context (and
//     the forge client's shorter timeout), so after the intent age no forge
//     request of that send can still be in flight. Its outcome is unknown
//     for good, which is what uncertain records. A send begins only from
//     pending, and every write fence and every release back to pending
//     admits an intent only while it is younger than its intent age less
//     FeedbackSendWindow (feedbackSendable): an intent that passed its fence
//     is counted until its forge write has ended, and a stale intent is
//     never fenced live or released to be sent again. A stale intent can
//     produce no further effect, so it is not work in flight;
//   - liveness: the drain polls this same read-only definition before any
//     disconnect runs. Aging inside DisconnectRepository alone would leave a
//     drain waiting forever once the release manager is gone or its
//     feedback option is off (Sender.Step returns before its sweep);
//   - ownership: the feedback journals stay written only by the release
//     manager's sweep. The stale row stays in intent until a release
//     manager for the repository sweeps it; quiescence, the drain,
//     DisconnectRepository and any later unbind read the rule, none of them
//     writes it.
//
// The same rule bounds the release manager's other forge journals (issue
// #1761): a planned external review round counts until its deadline (the
// bound ExpireExternalReviewRounds and the derivation and push gates use), a
// supersession intent counts while it started within
// SupersessionIntentAge, an external review reply or resolution intent
// within ExternalReviewIntentAge, and a pending retired branch deletion
// within RetiredBranchAge of its supersession. Each age is the one its sweep
// uses (ObserveMergeStrandings and DisconnectRepository for supersessions,
// SweepExternalReviewIntents for replies; a branch deletion has no sweep and
// is abandoned in place), and each write fence (MergeSupersessionLive,
// ExternalReviewIntentLive, RetiredBranchLive), selection (NextRetiredBranch)
// and release (FinishMergeSupersession not-sent) admits a row only within
// the age less FeedbackSendWindow. Every other class needs no age: it is
// queued work or a decision its stage ends (aging would drop work), it has
// an expiry already in its predicate, or it is resolved by an operator by
// design (an uncertain effect, an undelivered message);
// docs/operations/merge-controller.md lists each.
var repositoryQuiescenceQuery = `WITH
 gen AS (SELECT id,work_item_uuid,expires_at,state,payload FROM public.execution_requests WHERE repository=$1),
 pub AS (SELECT p.id,p.state FROM public.publication_requests p WHERE p.candidate_id IN (SELECT id FROM gen)),
 mrg AS (SELECT m.id,m.state,g.work_item_uuid AS wi,g.payload AS gp FROM public.merge_requests m
   JOIN public.publication_requests p ON p.id=m.publication_id JOIN gen g ON g.id=p.candidate_id),
 bld AS (SELECT b.id,b.state,mrg.wi,mrg.gp FROM public.build_requests b JOIN mrg ON mrg.id=b.merge_id),
 prv AS (SELECT v.id,v.state,bld.wi,bld.gp FROM public.provenance_requests v JOIN bld ON bld.id=v.build_id),
 prm AS (SELECT r.id,r.state,prv.wi,prv.gp FROM public.promotion_requests r JOIN prv ON prv.id=r.provenance_id),
 dep AS (SELECT d.id,d.state,prm.wi,prm.gp FROM public.deployment_requests d JOIN prm ON prm.id=d.promotion_id)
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
 (SELECT count(*) FROM public.merge_strandings s WHERE s.repository=$1 AND s.state='intent' AND s.started_at>clock_timestamp()-interval '` + seconds(SupersessionIntentAge) + `'),
 (SELECT count(*) FROM public.merge_strandings s WHERE s.repository=$1 AND s.branch_state='pending' AND s.finished_at>clock_timestamp()-interval '` + seconds(RetiredBranchAge) + `'),
 (SELECT count(*) FROM public.merge_effects f WHERE f.request_id IN (SELECT id FROM mrg) AND f.completed_at IS NULL AND f.not_sent_at IS NULL)
  + (SELECT count(*) FROM public.publication_effects f WHERE f.request_id IN (SELECT id FROM pub) AND f.completed_at IS NULL AND f.not_sent_at IS NULL),
 (SELECT count(*) FROM public.external_review_rounds x WHERE x.publication_id IN (SELECT id FROM pub) AND x.state='planned' AND x.deadline_at>clock_timestamp()),
 (SELECT count(*) FROM public.external_review_replies x WHERE x.publication_id IN (SELECT id FROM pub)
   AND ((x.state='intent' AND x.created_at>clock_timestamp()-interval '` + seconds(ExternalReviewIntentAge) + `')
    OR (x.resolve_state='intent' AND x.resolve_started_at>clock_timestamp()-interval '` + seconds(ExternalReviewIntentAge) + `'))),
 (SELECT count(*) FROM public.stop_feedback s WHERE s.repository=$1 AND ((s.state='intent' AND s.started_at>clock_timestamp()-interval '` + seconds(StopFeedbackIntentAge) + `')
   OR (s.state='pending' AND s.created_at>clock_timestamp()-interval '` + seconds(StopFeedbackPendingAge) + `')
   OR (s.note_state='intent' AND s.note_started_at>clock_timestamp()-interval '` + seconds(StopFeedbackIntentAge) + `')
   OR (s.note_state='pending' AND s.note_created_at>clock_timestamp()-interval '` + seconds(StopFeedbackPendingAge) + `')))
  + (SELECT count(*) FROM public.admission_feedback s WHERE s.repository=$1 AND ((s.state='intent' AND s.started_at>clock_timestamp()-interval '` + seconds(AdmissionFeedbackIntentAge) + `')
   OR (s.state='pending' AND s.created_at>clock_timestamp()-interval '` + seconds(AdmissionFeedbackPendingAge) + `')))
  + (SELECT count(*) FROM public.readiness_feedback s WHERE s.repository=$1 AND ((s.state='intent' AND s.started_at>clock_timestamp()-interval '` + seconds(ReadinessFeedbackIntentAge) + `')
   OR (s.state='pending' AND s.created_at>clock_timestamp()-interval '` + seconds(ReadinessFeedbackPendingAge) + `'))),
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
 (SELECT count(*) FROM public.review_feedback f JOIN public.review_runs r ON r.id=f.review_id JOIN gen g ON g.id=r.candidate_id
   WHERE r.state='failed' AND r.reason='request-changes' AND r.cleanup_state='complete'
   AND NOT EXISTS(SELECT 1 FROM public.review_repair_handoffs h WHERE h.review_id=f.review_id)
   AND NOT EXISTS(SELECT 1 FROM public.external_repair_executions x WHERE x.child_request_id=r.candidate_id))
  + (SELECT count(*) FROM public.verification_refusals f JOIN public.verification_requests v ON v.id=f.verification_id JOIN gen g ON g.id=v.candidate_id
   WHERE v.state='failed' AND v.reason='comparison-failed' AND v.cleanup_state='complete' AND v.payload_digest=f.payload_digest
   AND NOT EXISTS(SELECT 1 FROM public.verification_repair_handoffs h WHERE h.verification_id=f.verification_id))
  + (SELECT count(*) FROM public.review_repair_handoffs h JOIN public.model_budgets b ON b.work_item_uuid=h.work_item_uuid
   JOIN public.review_runs rr ON rr.id=h.review_id JOIN gen g ON g.id=rr.candidate_id
   LEFT JOIN public.execution_repairs r ON r.work_item_uuid=h.work_item_uuid AND r.parent_review_id=h.review_id
   WHERE NOT EXISTS(SELECT 1 FROM public.review_repair_stops s WHERE s.review_id=h.review_id)
   AND (h.outcome<>'forwarded' OR NOT EXISTS(SELECT 1 FROM public.execution_requests e WHERE e.id=r.child_request_id)))
  + (SELECT count(*) FROM public.verification_repair_handoffs h JOIN public.model_budgets b ON b.work_item_uuid=h.work_item_uuid
   JOIN public.verification_requests vv ON vv.id=h.verification_id JOIN gen g ON g.id=vv.candidate_id
   LEFT JOIN public.execution_repairs r ON r.work_item_uuid=h.work_item_uuid AND r.parent_verification_id=h.verification_id
   WHERE NOT EXISTS(SELECT 1 FROM public.verification_repair_stops s WHERE s.verification_id=h.verification_id)
   AND (h.outcome<>'forwarded' OR NOT EXISTS(SELECT 1 FROM public.execution_requests e WHERE e.id=r.child_request_id))),
 (SELECT count(*) FROM mrg x WHERE x.state='merged' AND NOT EXISTS(SELECT 1 FROM public.build_requests b WHERE b.merge_id=x.id) AND EXISTS(SELECT 1 FROM public.work_items w WHERE w.uuid=x.wi AND w.status='running') AND EXISTS(SELECT 1 FROM public.intake_heads ih JOIN public.intake_observations io ON io.repository=ih.repository AND io.issue_number=ih.issue_number AND io.generation=ih.generation AND io.content_key=ih.content_key WHERE ih.repository=$1 AND io.observed_at>clock_timestamp()-interval '` + releaseObservationWindow + `' AND ih.issue_number=CASE WHEN convert_from(x.gp,'UTF8') IS JSON OBJECT THEN (convert_from(x.gp,'UTF8')::jsonb->>'issueNumber')::integer END))
  + (SELECT count(*) FROM bld x WHERE x.state='built' AND NOT EXISTS(SELECT 1 FROM public.provenance_requests v WHERE v.build_id=x.id) AND EXISTS(SELECT 1 FROM public.work_items w WHERE w.uuid=x.wi AND w.status='running') AND EXISTS(SELECT 1 FROM public.intake_heads ih JOIN public.intake_observations io ON io.repository=ih.repository AND io.issue_number=ih.issue_number AND io.generation=ih.generation AND io.content_key=ih.content_key WHERE ih.repository=$1 AND io.observed_at>clock_timestamp()-interval '` + releaseObservationWindow + `' AND ih.issue_number=CASE WHEN convert_from(x.gp,'UTF8') IS JSON OBJECT THEN (convert_from(x.gp,'UTF8')::jsonb->>'issueNumber')::integer END))
  + (SELECT count(*) FROM prv x WHERE x.state='verified' AND NOT EXISTS(SELECT 1 FROM public.promotion_requests r WHERE r.provenance_id=x.id) AND EXISTS(SELECT 1 FROM public.work_items w WHERE w.uuid=x.wi AND w.status='running') AND EXISTS(SELECT 1 FROM public.intake_heads ih JOIN public.intake_observations io ON io.repository=ih.repository AND io.issue_number=ih.issue_number AND io.generation=ih.generation AND io.content_key=ih.content_key WHERE ih.repository=$1 AND io.observed_at>clock_timestamp()-interval '` + releaseObservationWindow + `' AND ih.issue_number=CASE WHEN convert_from(x.gp,'UTF8') IS JSON OBJECT THEN (convert_from(x.gp,'UTF8')::jsonb->>'issueNumber')::integer END))
  + (SELECT count(*) FROM prm x WHERE x.state='planned' AND NOT EXISTS(SELECT 1 FROM public.deployment_requests d WHERE d.promotion_id=x.id) AND EXISTS(SELECT 1 FROM public.work_items w WHERE w.uuid=x.wi AND w.status='running') AND EXISTS(SELECT 1 FROM public.intake_heads ih JOIN public.intake_observations io ON io.repository=ih.repository AND io.issue_number=ih.issue_number AND io.generation=ih.generation AND io.content_key=ih.content_key WHERE ih.repository=$1 AND io.observed_at>clock_timestamp()-interval '` + releaseObservationWindow + `' AND ih.issue_number=CASE WHEN convert_from(x.gp,'UTF8') IS JSON OBJECT THEN (convert_from(x.gp,'UTF8')::jsonb->>'issueNumber')::integer END))
  + (SELECT count(*) FROM dep x WHERE x.state='deployed' AND NOT EXISTS(SELECT 1 FROM public.terminal_requests t WHERE t.deployment_id=x.id) AND EXISTS(SELECT 1 FROM public.work_items w WHERE w.uuid=x.wi AND w.status='running') AND EXISTS(SELECT 1 FROM public.intake_heads ih JOIN public.intake_observations io ON io.repository=ih.repository AND io.issue_number=ih.issue_number AND io.generation=ih.generation AND io.content_key=ih.content_key WHERE ih.repository=$1 AND io.observed_at>clock_timestamp()-interval '` + releaseObservationWindow + `' AND ih.issue_number=CASE WHEN convert_from(x.gp,'UTF8') IS JSON OBJECT THEN (convert_from(x.gp,'UTF8')::jsonb->>'issueNumber')::integer END))
  + (SELECT count(*) FROM public.terminal_requests t JOIN dep x ON x.id=t.deployment_id WHERE t.state='completed'
   AND NOT EXISTS(SELECT 1 FROM public.production_handoffs h WHERE h.terminal_id=t.id)
   AND EXISTS(SELECT 1 FROM public.work_items w WHERE w.uuid=x.wi AND w.status IN ('running','blocked'))),
 (SELECT count(*) FROM public.execution_lifecycles l JOIN gen ON gen.id=l.request_id WHERE gen.state='stopped' AND l.cleanup_state='pending')
  + (SELECT count(*) FROM public.verification_requests v WHERE v.candidate_id IN (SELECT id FROM gen) AND v.state IN ('passed','failed') AND v.cleanup_state='pending')
  + (SELECT count(*) FROM public.review_runs r WHERE r.candidate_id IN (SELECT id FROM gen) AND r.state IN ('passed','failed') AND r.cleanup_state='pending')
  + (SELECT count(*) FROM bld x JOIN public.build_requests b ON b.id=x.id WHERE b.claim_token IS NOT NULL AND b.state IN ('failed','built')
   AND EXISTS(SELECT 1 FROM public.build_slots t WHERE t.request_id=b.id) AND NOT EXISTS(SELECT 1 FROM public.build_cleanups c WHERE c.request_id=b.id))
  + (SELECT count(*) FROM public.deployment_browser_intents i JOIN public.deployment_browser_pods p ON p.id=i.id AND NOT p.not_sent
   WHERE i.deployment_id IN (SELECT id FROM dep) AND NOT EXISTS(SELECT 1 FROM public.deployment_browser_evidence e WHERE e.id=i.id)
   AND NOT EXISTS(SELECT 1 FROM public.deployment_browser_cleanups c WHERE c.id=i.id)),
 (SELECT count(DISTINCT g.work_item_uuid) FROM public.publication_requests p JOIN gen g ON g.id=p.candidate_id JOIN public.work_items w ON w.uuid=g.work_item_uuid
   WHERE p.state='published' AND w.status='running'
    AND NOT EXISTS(SELECT 1 FROM public.merge_strandings s WHERE s.publication_id=p.id AND s.state IN ('superseded','merged'))
    AND NOT EXISTS(SELECT 1 FROM public.merge_requests m WHERE m.publication_id=p.id AND m.state='failed' AND m.reason NOT IN (` + mergeOpenReasons + `))
    AND (SELECT count(*) FROM public.merge_requests m WHERE m.publication_id=p.id AND m.reason<>'` + MergeRequiredCheckInfraRetry + `')<` + strconv.Itoa(MergeAttempts) + `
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
		return RepositoryQuiescence{}, quiescenceRefusal(err)
	}
	return out, nil
}

// InspectRepositoryQuiescence reports repository's quiescence. It runs as the
// installation's maintenance identity (a superuser or BYPASSRLS owner on a
// primary, with row security off so no role reads a filtered view) in a
// read-only transaction, holding the maintenance advisory lock shared: it
// waits for no migration, upgrade fence or disconnect, and is refused while
// one holds the lock. It writes nothing. Every refusal but
// ErrRepositoryMaintenanceIdentity is a RepositoryQuiescenceRefusal naming
// its reason class (maintenance-lock-busy for the lock).
func (db *DB) InspectRepositoryQuiescence(ctx context.Context, repository string) (RepositoryQuiescence, error) {
	if db == nil || db.Pool == nil {
		return RepositoryQuiescence{}, RepositoryQuiescenceRefusal{Reason: QuiescenceReasonConnectionFailed}
	}
	if !laneRepository.MatchString(repository) {
		return RepositoryQuiescence{}, RepositoryQuiescenceRefusal{Reason: QuiescenceReasonInvalidRequest}
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var out RepositoryQuiescence
	err := db.WithTx(ctx, func(tx *sql.Tx) error {
		for _, statement := range []string{`SET TRANSACTION READ ONLY`, `SET LOCAL statement_timeout='5000ms'`, `SET LOCAL lock_timeout='2000ms'`, `SET LOCAL row_security=off`} {
			if _, err := tx.ExecContext(ctx, statement); err != nil {
				return quiescenceRefusal(err)
			}
		}
		var identity bool
		if err := tx.QueryRowContext(ctx, `SELECT NOT pg_is_in_recovery()
 AND EXISTS(SELECT 1 FROM pg_roles WHERE rolname=current_user AND (rolsuper OR rolbypassrls))`).Scan(&identity); err != nil {
			return quiescenceRefusal(err)
		}
		if !identity {
			return ErrRepositoryMaintenanceIdentity
		}
		var locked bool
		if err := tx.QueryRowContext(ctx, `SELECT pg_try_advisory_xact_lock_shared(73421019)`).Scan(&locked); err != nil {
			return quiescenceRefusal(err)
		}
		if !locked {
			// Refused, never waited for: a migration, upgrade fence or
			// repository connection change holds the lock exclusively.
			return RepositoryQuiescenceRefusal{Reason: QuiescenceReasonLockBusy}
		}
		var err error
		out, err = repositoryQuiescence(ctx, tx, repository)
		return err
	})
	if errors.Is(err, ErrRepositoryMaintenanceIdentity) {
		return RepositoryQuiescence{}, ErrRepositoryMaintenanceIdentity
	}
	if err != nil {
		// Begin and commit failures arrive unclassified; a refusal keeps
		// its class.
		return RepositoryQuiescence{}, quiescenceRefusal(err)
	}
	return out, nil
}
