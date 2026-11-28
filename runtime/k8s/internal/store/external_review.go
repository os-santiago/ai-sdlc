package store

import (
	"context"
	"errors"
	"regexp"
	"time"
)

// ErrExternalReview refuses an external review journal operation.
var ErrExternalReview = errors.New("external review journal refused")

var (
	externalRoundID   = regexp.MustCompile(`^external-repair-[a-f0-9]{64}$`)
	externalThreadID  = regexp.MustCompile(`^PRRT_[A-Za-z0-9_-]{1,96}$`)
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
// intent: "sent" after a confirmed forge reply, "uncertain" otherwise.
func (db *DB) FinishExternalReviewReply(ctx context.Context, publicationID, threadID, state string) error {
	return db.externalReplyStep(ctx, `UPDATE external_review_replies SET state=$3,finished_at=clock_timestamp()
 WHERE publication_id=$1 AND thread_id=$2 AND state='intent'`, publicationID, threadID, state, "sent", "uncertain")
}

// BeginExternalReviewResolve records the intent to resolve a thread whose
// reply was sent and whose resolution the reply row allows. It returns false
// when the thread is not resolvable or already has a resolution row.
func (db *DB) BeginExternalReviewResolve(ctx context.Context, publicationID, threadID string) (bool, error) {
	if !publicationIDPattern.MatchString(publicationID) || !externalThreadID.MatchString(threadID) {
		return false, ErrExternalReview
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "release-manager") != nil {
		return false, ErrExternalReview
	}
	result, e := db.Pool.ExecContext(ctx, `UPDATE external_review_replies SET resolve_state='intent'
 WHERE publication_id=$1 AND thread_id=$2 AND resolve AND state='sent' AND resolve_state='none'`, publicationID, threadID)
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

func (db *DB) externalReplyStep(ctx context.Context, query, publicationID, threadID, state string, allowed ...string) error {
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
	result, e := db.Pool.ExecContext(ctx, query, publicationID, threadID, state)
	if e != nil {
		return ErrExternalReview
	}
	if n, e := result.RowsAffected(); e != nil || n != 1 {
		return ErrExternalReview
	}
	return nil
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
