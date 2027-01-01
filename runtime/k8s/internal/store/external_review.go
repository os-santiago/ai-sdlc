package store

import (
	"context"
	"errors"
	"regexp"
	"strconv"
	"time"
)

// ErrExternalReview refuses an external review journal operation.
var ErrExternalReview = errors.New("external review journal refused")

var (
	externalRoundID   = regexp.MustCompile(`^external-repair-[a-f0-9]{64}$`)
	externalThreadID  = regexp.MustCompile(`^PRRT_[A-Za-z0-9_-]{1,96}$`)
	externalCommentID = regexp.MustCompile(`^[A-Za-z0-9_=-]{1,200}$`)
	externalReplyCode = regexp.MustCompile(`^[a-z][a-z-]{0,39}$`)
)

// ExternalReviewRound is one planned repair round (externalreview.Lineage
// and its sanitized items, as JSON).
type ExternalReviewRound struct {
	ID, PublicationID             string
	Round                         int
	Lineage, Items                []byte
	LineageSHA256, FeedbackSHA256 string
	DeadlineAt                    time.Time
}

// ExternalReviewRoundRecord is a stored round with its state.
type ExternalReviewRoundRecord struct {
	ExternalReviewRound
	State, ResultHead string
}

func (r ExternalReviewRound) valid() bool {
	return externalRoundID.MatchString(r.ID) && publicationIDPattern.MatchString(r.PublicationID) && r.Round >= 1 && r.Round <= 3 &&
		len(r.Lineage) >= 2 && len(r.Lineage) <= 4096 && len(r.Items) >= 2 && len(r.Items) <= 16384 &&
		modelDigest.MatchString(r.LineageSHA256) && modelDigest.MatchString(r.FeedbackSHA256) && !r.DeadlineAt.IsZero()
}

// PlanExternalReviewRound records a planned round. The store refuses a second
// open round of the publication, a repeated round number, and a deadline not
// in the future (the database clock decides).
//
// It does not check for a required-check-failed merge stop
// (MergeJournal.RefuseMerge), and need not: a round planned after such a stop
// can never move the pull request's head, because every forge write of the
// round, the push included, first passes the external review write fence,
// which refuses a publication with any merge request other than a not-sent
// one. RefuseMerge in turn refuses while a round is planned and before its
// deadline, the only state a round pushes from.
func (db *DB) PlanExternalReviewRound(ctx context.Context, r ExternalReviewRound) error {
	if !r.valid() {
		return ErrExternalReview
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "release-manager") != nil {
		return ErrExternalReview
	}
	result, e := db.Pool.ExecContext(ctx, `INSERT INTO external_review_rounds(id,publication_id,round,lineage,lineage_sha256,items,feedback_sha256,deadline_at)
 SELECT $1,$2,$3,$4,$5,$6,$7,$8 WHERE $8::timestamptz > clock_timestamp()`, r.ID, r.PublicationID, r.Round, r.Lineage, r.LineageSHA256, r.Items, r.FeedbackSHA256, r.DeadlineAt)
	if e != nil {
		return ErrExternalReview
	}
	if n, e := result.RowsAffected(); e != nil || n != 1 {
		return ErrExternalReview
	}
	return nil
}

// PlanCIFailureRound records a planned CI-failure repair round
// (cifailureflow). Beyond PlanExternalReviewRound's bounds it refuses a late
// round at the journal: when the publication has any merge request that is
// queued, claimed or merged, or failed with an outcome other than provably
// not sent — a recorded required-check-failed stop (MergeJournal.RefuseMerge)
// included — the publication is over and no CI round may start. The
// RefuseMerge the CI-failure step precedes cannot have recorded yet: the
// round is planned in the same poll, and refusing a later recording is what
// keeps the at-most-one-CI-round budget a journal invariant, not only a
// planner decision.
func (db *DB) PlanCIFailureRound(ctx context.Context, r ExternalReviewRound) error {
	if !r.valid() {
		return ErrExternalReview
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "release-manager") != nil {
		return ErrExternalReview
	}
	result, e := db.Pool.ExecContext(ctx, `INSERT INTO external_review_rounds(id,publication_id,round,lineage,lineage_sha256,items,feedback_sha256,deadline_at)
 SELECT $1,$2,$3,$4,$5,$6,$7,$8 WHERE $8::timestamptz > clock_timestamp()
  AND NOT EXISTS(SELECT 1 FROM merge_requests m WHERE m.publication_id=$2
   AND (m.state IN ('queued','claimed','merged') OR m.reason NOT IN (`+mergeOpenReasons+`)))`,
		r.ID, r.PublicationID, r.Round, r.Lineage, r.LineageSHA256, r.Items, r.FeedbackSHA256, r.DeadlineAt)
	if e != nil {
		return ErrExternalReview
	}
	if n, e := result.RowsAffected(); e != nil || n != 1 {
		return ErrExternalReview
	}
	return nil
}

// ExternalReviewRounds returns a publication's rounds in round order.
func (db *DB) ExternalReviewRounds(ctx context.Context, publicationID string) ([]ExternalReviewRoundRecord, error) {
	if !publicationIDPattern.MatchString(publicationID) {
		return nil, ErrExternalReview
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "release-manager") != nil {
		return nil, ErrExternalReview
	}
	rows, e := db.Pool.QueryContext(ctx, `SELECT id,publication_id,round,lineage,lineage_sha256,items,feedback_sha256,deadline_at,state,result_head
 FROM external_review_rounds WHERE publication_id=$1 ORDER BY round LIMIT 4`, publicationID)
	if e != nil {
		return nil, observationError(e)
	}
	defer rows.Close()
	out := []ExternalReviewRoundRecord{}
	for rows.Next() {
		var r ExternalReviewRoundRecord
		if rows.Scan(&r.ID, &r.PublicationID, &r.Round, &r.Lineage, &r.LineageSHA256, &r.Items, &r.FeedbackSHA256, &r.DeadlineAt, &r.State, &r.ResultHead) != nil {
			return nil, ErrExternalReview
		}
		out = append(out, r)
	}
	if rows.Err() != nil || len(out) > 3 {
		return nil, ErrExternalReview
	}
	return out, nil
}

// ExpireExternalReviewRounds ends every planned round past its deadline. An
// expired round still counts against the publication's budget.
func (db *DB) ExpireExternalReviewRounds(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "release-manager") != nil {
		return ErrExternalReview
	}
	if _, e := db.Pool.ExecContext(ctx, `UPDATE external_review_rounds SET state='expired',finished_at=clock_timestamp()
 WHERE state='planned' AND deadline_at<=clock_timestamp()`); e != nil {
		return ErrExternalReview
	}
	return nil
}

// ExternalReviewReply is the journal key and content digest of one reply.
type ExternalReviewReply struct {
	PublicationID, ThreadID string
	// Kind is "addressed" (with RoundID) or "not-applicable" (with Code).
	Kind, Code, RoundID string
	BodySHA256          string
	Resolve             bool
}

func (r ExternalReviewReply) valid() bool {
	if !publicationIDPattern.MatchString(r.PublicationID) || !externalThreadID.MatchString(r.ThreadID) || !modelDigest.MatchString(r.BodySHA256) {
		return false
	}
	switch r.Kind {
	case "addressed":
		return externalRoundID.MatchString(r.RoundID) && r.Code == ""
	case "not-applicable":
		return r.RoundID == "" && externalReplyCode.MatchString(r.Code)
	}
	return false
}

// BeginExternalReviewReply records the intent to reply on a thread before the
// forge call. It returns false, without error, when the thread already has a
// reply row in any state: a thread is replied to at most once, and a reply
// whose outcome is unknown is never sent again.
func (db *DB) BeginExternalReviewReply(ctx context.Context, r ExternalReviewReply) (bool, error) {
	if !r.valid() {
		return false, ErrExternalReview
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "release-manager") != nil {
		return false, ErrExternalReview
	}
	var round any
	if r.RoundID != "" {
		round = r.RoundID
	}
	result, e := db.Pool.ExecContext(ctx, `INSERT INTO external_review_replies(publication_id,thread_id,kind,code,round_id,body_sha256,resolve)
 VALUES($1,$2,$3,$4,$5,$6,$7) ON CONFLICT (publication_id,thread_id) DO NOTHING`, r.PublicationID, r.ThreadID, r.Kind, r.Code, round, r.BodySHA256, r.Resolve)
	if e != nil {
		return false, ErrExternalReview
	}
	n, e := result.RowsAffected()
	if e != nil {
		return false, ErrExternalReview
	}
	return n == 1, nil
}

// FinishExternalReviewReply records a reply's outcome exactly once from
// intent: "sent" after a confirmed forge reply, with the node ID of the
// comment it posted, or "uncertain" (with no comment ID) otherwise. Only a
// journaled comment ID ever vouches for a comment by ai-sdlc's own login.
func (db *DB) FinishExternalReviewReply(ctx context.Context, publicationID, threadID, state, commentID string) error {
	if (state == "sent") != (commentID != "") || (commentID != "" && !externalCommentID.MatchString(commentID)) {
		return ErrExternalReview
	}
	return db.externalReplyStepWith(ctx, `UPDATE external_review_replies SET state=$3,comment_id=NULLIF($4,''),finished_at=clock_timestamp()
 WHERE publication_id=$1 AND thread_id=$2 AND state='intent'`, publicationID, threadID, state, []any{commentID}, "sent", "uncertain")
}

// BeginExternalReviewResolve records the intent to resolve a thread whose
// reply was sent and that may be resolved: an addressed thread, or a
// not-applicable one whose code is outdated (externalreview.Resolvable; the
// table's constraint enforces the same set). It marks the row resolvable, so
// a thread answered while resolution was off is resolved once the policy
// allows it. It returns false when the thread is not resolvable, its reply
// was not sent, or it already has a resolution row; a failed attempt leaves
// no row change and is retried by the next step.
func (db *DB) BeginExternalReviewResolve(ctx context.Context, publicationID, threadID string) (bool, error) {
	if !publicationIDPattern.MatchString(publicationID) || !externalThreadID.MatchString(threadID) {
		return false, ErrExternalReview
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "release-manager") != nil {
		return false, ErrExternalReview
	}
	result, e := db.Pool.ExecContext(ctx, `UPDATE external_review_replies SET resolve=true,resolve_state='intent',resolve_started_at=clock_timestamp()
 WHERE publication_id=$1 AND thread_id=$2 AND state='sent' AND resolve_state='none' AND (kind='addressed' OR code='outdated')`, publicationID, threadID)
	if e != nil {
		return false, ErrExternalReview
	}
	n, e := result.RowsAffected()
	if e != nil {
		return false, ErrExternalReview
	}
	return n == 1, nil
}

// FinishExternalReviewResolve records a resolution's outcome exactly once
// from intent: "resolved" or "uncertain".
func (db *DB) FinishExternalReviewResolve(ctx context.Context, publicationID, threadID, state string) error {
	return db.externalReplyStep(ctx, `UPDATE external_review_replies SET resolve_state=$3
 WHERE publication_id=$1 AND thread_id=$2 AND resolve_state='intent'`, publicationID, threadID, state, "resolved", "uncertain")
}

// ExternalReviewIntentAge is how long a reply or resolution may stay in
// intent before SweepExternalReviewIntents records it uncertain. It is far
// longer than one planning step (bounded to a minute, each write to
// seconds), so the sweep never races a live write.
const ExternalReviewIntentAge = 10 * time.Minute

// ExternalReviewIntentLive is the journal half of a reply's or resolution's
// write fence (issue #1761): the row is still in intent (the reply, or with
// resolve its resolution) and started within its send bound
// (ExternalReviewIntentAge less FeedbackSendWindow, feedbackSendable), so
// repository quiescence counts it until its forge request has ended and a
// write is never sent for an intent quiescence stopped counting.
func (db *DB) ExternalReviewIntentLive(ctx context.Context, publicationID, threadID string, resolve bool) (bool, error) {
	if !publicationIDPattern.MatchString(publicationID) || !externalThreadID.MatchString(threadID) {
		return false, ErrExternalReview
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "release-manager") != nil {
		return false, ErrExternalReview
	}
	predicate := `state='intent' AND ` + feedbackSendable("created_at", ExternalReviewIntentAge)
	if resolve {
		predicate = `resolve_state='intent' AND ` + feedbackSendable("resolve_started_at", ExternalReviewIntentAge)
	}
	var live bool
	if e := db.Pool.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM external_review_replies WHERE publication_id=$1 AND thread_id=$2 AND `+predicate+`)`,
		publicationID, threadID).Scan(&live); e != nil {
		return false, ErrExternalReview
	}
	return live, nil
}

// SweepExternalReviewIntents records every reply or resolution left in
// intent for longer than ExternalReviewIntentAge (a release manager killed
// between the intent and its outcome, or a failed finish) as uncertain, and
// expires planned rounds past their deadline. Uncertain is final: such a
// reply is never sent again and such a resolution never retried, so the
// sweep keeps at-most-once. It returns the rows it changed. Without it a
// stranded intent would block every later configuration upgrade (the
// upgrade fence refuses in-flight journal rows).
func (db *DB) SweepExternalReviewIntents(ctx context.Context) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "release-manager") != nil {
		return 0, ErrExternalReview
	}
	age := strconv.Itoa(int(ExternalReviewIntentAge / time.Second))
	var total int64
	for _, query := range []string{
		`UPDATE external_review_replies SET state='uncertain',finished_at=clock_timestamp()
 WHERE state='intent' AND created_at<=clock_timestamp()-interval '` + age + ` seconds'`,
		`UPDATE external_review_replies SET resolve_state='uncertain'
 WHERE resolve_state='intent' AND resolve_started_at<=clock_timestamp()-interval '` + age + ` seconds'`,
		`UPDATE external_review_rounds SET state='expired',finished_at=clock_timestamp()
 WHERE state='planned' AND deadline_at<=clock_timestamp()`,
	} {
		result, e := db.Pool.ExecContext(ctx, query)
		if e != nil {
			return total, ErrExternalReview
		}
		n, e := result.RowsAffected()
		if e != nil {
			return total, ErrExternalReview
		}
		total += n
	}
	return total, nil
}

// ExternalReviewPublicationLive reports whether the publication is still
// the one an external review write may act for: published for the given
// candidate, with no merge attempt queued, claimed, merged, or failed with
// an outcome other than provably not sent. The write fence re-checks it
// before every forge write.
func (db *DB) ExternalReviewPublicationLive(ctx context.Context, publicationID, candidateID string) (bool, error) {
	if !publicationIDPattern.MatchString(publicationID) || candidateID == "" || len(candidateID) > 128 {
		return false, ErrExternalReview
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "release-manager") != nil {
		return false, ErrExternalReview
	}
	var live bool
	if e := db.Pool.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM published_records f JOIN publication_requests p ON p.id=f.publication_id
 WHERE f.publication_id=$1 AND p.candidate_id=$2 AND p.state='published'
  AND NOT EXISTS(SELECT 1 FROM merge_requests m WHERE m.publication_id=f.publication_id
   AND (m.state IN ('queued','claimed','merged') OR (m.state='failed' AND m.reason NOT IN (`+mergeOpenReasons+`)))))`, publicationID, candidateID).Scan(&live); e != nil {
		return false, observationError(e)
	}
	return live, nil
}

func (db *DB) externalReplyStep(ctx context.Context, query, publicationID, threadID, state string, allowed ...string) error {
	return db.externalReplyStepWith(ctx, query, publicationID, threadID, state, nil, allowed...)
}

// externalReplyStepWith is externalReplyStep with extra query arguments
// after the state ($4 on).
func (db *DB) externalReplyStepWith(ctx context.Context, query, publicationID, threadID, state string, extra []any, allowed ...string) error {
	ok := false
	for _, a := range allowed {
		ok = ok || state == a
	}
	if !ok || !publicationIDPattern.MatchString(publicationID) || !externalThreadID.MatchString(threadID) {
		return ErrExternalReview
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "release-manager") != nil {
		return ErrExternalReview
	}
	result, e := db.Pool.ExecContext(ctx, query, append([]any{publicationID, threadID, state}, extra...)...)
	if e != nil {
		return ErrExternalReview
	}
	if n, e := result.RowsAffected(); e != nil || n != 1 {
		return ErrExternalReview
	}
	return nil
}

// ExternalReviewSentReplies returns, per thread of a publication, the node
// IDs of the comments ai-sdlc journaled as sent replies (state sent with a
// comment ID; an uncertain reply has none, so an unconfirmed reply never
// vouches for a comment). Triage takes a comment by ai-sdlc's own login as
// ai-sdlc's only when its ID is one of these.
func (db *DB) ExternalReviewSentReplies(ctx context.Context, publicationID string) (map[string][]string, error) {
	if !publicationIDPattern.MatchString(publicationID) {
		return nil, ErrExternalReview
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "release-manager") != nil {
		return nil, ErrExternalReview
	}
	rows, e := db.Pool.QueryContext(ctx, `SELECT thread_id,comment_id FROM external_review_replies WHERE publication_id=$1 AND state='sent' AND comment_id IS NOT NULL ORDER BY thread_id LIMIT 101`, publicationID)
	if e != nil {
		return nil, observationError(e)
	}
	defer rows.Close()
	out := map[string][]string{}
	n := 0
	for rows.Next() {
		var id, comment string
		if rows.Scan(&id, &comment) != nil {
			return nil, ErrExternalReview
		}
		out[id] = append(out[id], comment)
		n++
	}
	if rows.Err() != nil || n > 100 {
		return nil, ErrExternalReview
	}
	return out, nil
}

// ExternalReviewReplied returns the threads of a publication that already have
// a reply row (in any state).
func (db *DB) ExternalReviewReplied(ctx context.Context, publicationID string) (map[string]bool, error) {
	if !publicationIDPattern.MatchString(publicationID) {
		return nil, ErrExternalReview
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "release-manager") != nil {
		return nil, ErrExternalReview
	}
	rows, e := db.Pool.QueryContext(ctx, `SELECT thread_id FROM external_review_replies WHERE publication_id=$1 LIMIT 101`, publicationID)
	if e != nil {
		return nil, observationError(e)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if rows.Scan(&id) != nil {
			return nil, ErrExternalReview
		}
		out[id] = true
	}
	if rows.Err() != nil || len(out) > 100 {
		return nil, ErrExternalReview
	}
	return out, nil
}
