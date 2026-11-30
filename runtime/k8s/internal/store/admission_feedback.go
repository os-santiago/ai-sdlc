package store

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ErrAdmissionFeedback never carries driver errors or row contents.
var ErrAdmissionFeedback = errors.New("admission feedback journal denied")

// AdmissionFeedback is one journaled issue comment: the issue content
// revision it answers and the fixed decision and reason codes it renders
// (internal/admissionfeedback). It never holds issue text.
type AdmissionFeedback struct {
	Repository  string
	IssueNumber int
	Revision    string
	Generation  int64
	Decision    string
	Codes       []string
}

// AdmissionFeedbackPerIssue bounds the comments one issue can receive across
// all its revisions; superseded rows (never sent) do not count.
const AdmissionFeedbackPerIssue = 5

// AdmissionFeedbackIntentAge is how long a send may stay in intent before
// SweepAdmissionFeedback records it uncertain. One send is bounded to
// seconds, so the sweep never races a live write.
const AdmissionFeedbackIntentAge = 10 * time.Minute

var (
	feedbackRepository = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,100}/[A-Za-z0-9_.-]{1,100}$`)
	feedbackCode       = regexp.MustCompile(`^[a-z][a-z-]{0,39}$`)
)

func (f AdmissionFeedback) valid() bool {
	if !feedbackRepository.MatchString(f.Repository) || f.IssueNumber < 1 || !modelDigest.MatchString(f.Revision) || f.Generation < 1 || len(f.Codes) == 0 || len(f.Codes) > 16 {
		return false
	}
	switch f.Decision {
	case "needs-clarification", "requires-decomposition", "rejected":
	default:
		return false
	}
	for _, c := range f.Codes {
		if !feedbackCode.MatchString(c) {
			return false
		}
	}
	return true
}

// admissionFeedbackCurrent holds for a row (alias f) while the issue's newest
// intake revision is still the row's content revision and the newest
// admission decision of the issue evaluated that revision with the row's
// decision. An edited issue (a new content revision) or a re-evaluation with
// another outcome supersedes the row.
const admissionFeedbackCurrent = `EXISTS(SELECT 1 FROM intake_heads h JOIN intake_revisions r ON r.repository=h.repository AND r.issue_number=h.issue_number AND r.generation=h.generation
  WHERE h.repository=f.repository AND h.issue_number=f.issue_number AND r.revision=f.revision)
 AND EXISTS(SELECT 1 FROM admission_heads a JOIN admissions d ON d.repository=a.repository AND d.issue_number=a.issue_number AND d.issue_revision=f.revision||':'||a.generation::text
  WHERE a.repository=f.repository AND a.issue_number=f.issue_number AND d.decision=f.decision)`

// RecordAdmissionFeedback journals a pending comment for an admission
// decision. The admission controller calls it inside the signed transaction
// that records the decision, so the decision and its feedback are atomic.
// It records nothing, without error, when the revision already has a row
// (at most one comment per issue revision), when the issue reached
// AdmissionFeedbackPerIssue comments, or when the newest sent comment of the
// issue already carries the same decision and codes (an edit that fixes
// nothing does not repeat the same comment). It reports whether it recorded.
func RecordAdmissionFeedback(ctx context.Context, tx Querier, f AdmissionFeedback) (bool, error) {
	if !f.valid() {
		return false, ErrAdmissionFeedback
	}
	if err := AssertComponent(ctx, tx, "admission-controller"); err != nil {
		return false, ErrAdmissionFeedback
	}
	codes := strings.Join(f.Codes, ",")
	result, err := tx.ExecContext(ctx, `INSERT INTO admission_feedback(repository,issue_number,revision,generation,decision,codes)
 SELECT $1::text,$2::integer,$3::text,$4::bigint,$5::text,$6::text
 WHERE (SELECT count(*) FROM admission_feedback WHERE repository=$1::text AND issue_number=$2::integer AND state<>'superseded') < $7::bigint
  AND (SELECT decision||'|'||codes FROM admission_feedback WHERE repository=$1::text AND issue_number=$2::integer AND state='sent' ORDER BY finished_at DESC LIMIT 1) IS DISTINCT FROM $5::text||'|'||$6::text
 ON CONFLICT (repository,issue_number,revision) DO NOTHING`, f.Repository, f.IssueNumber, f.Revision, f.Generation, f.Decision, codes, AdmissionFeedbackPerIssue)
	if err != nil {
		return false, ErrAdmissionFeedback
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, ErrAdmissionFeedback
	}
	return n == 1, nil
}

// SweepAdmissionFeedback records every send left in intent for longer than
// AdmissionFeedbackIntentAge (a release manager stopped between the intent
// and its outcome) as uncertain, which is final, and supersedes every pending
// row of the repository that is no longer current. It returns the rows it
// changed.
func (db *DB) SweepAdmissionFeedback(ctx context.Context, repository string) (int64, error) {
	if !feedbackRepository.MatchString(repository) {
		return 0, ErrAdmissionFeedback
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "release-manager") != nil {
		return 0, ErrAdmissionFeedback
	}
	age := strconv.Itoa(int(AdmissionFeedbackIntentAge / time.Second))
	var total int64
	for _, query := range []string{
		`UPDATE admission_feedback SET state='uncertain',finished_at=clock_timestamp()
 WHERE repository=$1 AND state='intent' AND started_at<=clock_timestamp()-interval '` + age + ` seconds'`,
		`UPDATE admission_feedback f SET state='superseded',finished_at=clock_timestamp()
 WHERE f.repository=$1 AND f.state='pending' AND NOT (` + admissionFeedbackCurrent + `)`,
	} {
		result, err := db.Pool.ExecContext(ctx, query, repository)
		if err != nil {
			return total, ErrAdmissionFeedback
		}
		n, err := result.RowsAffected()
		if err != nil {
			return total, ErrAdmissionFeedback
		}
		total += n
	}
	return total, nil
}

// BeginAdmissionFeedback moves the oldest current pending row of the
// repository to intent and returns it. It returns false, without error, when
// there is none. Only an intent row is ever sent, and an intent is never
// returned again.
func (db *DB) BeginAdmissionFeedback(ctx context.Context, repository string) (AdmissionFeedback, bool, error) {
	var f AdmissionFeedback
	if !feedbackRepository.MatchString(repository) {
		return f, false, ErrAdmissionFeedback
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	found := false
	err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if AssertComponent(ctx, tx, "release-manager") != nil {
			return ErrAdmissionFeedback
		}
		var codes string
		err := tx.QueryRowContext(ctx, `SELECT f.repository,f.issue_number,f.revision,f.generation,f.decision,f.codes FROM admission_feedback f
 WHERE f.repository=$1 AND f.state='pending' AND `+admissionFeedbackCurrent+`
 ORDER BY f.created_at,f.issue_number LIMIT 1 FOR UPDATE OF f SKIP LOCKED`, repository).Scan(&f.Repository, &f.IssueNumber, &f.Revision, &f.Generation, &f.Decision, &codes)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return ErrAdmissionFeedback
		}
		f.Codes = strings.Split(codes, ",")
		if !f.valid() {
			return ErrAdmissionFeedback
		}
		result, err := tx.ExecContext(ctx, `UPDATE admission_feedback SET state='intent',started_at=clock_timestamp()
 WHERE repository=$1 AND issue_number=$2 AND revision=$3 AND state='pending'`, f.Repository, f.IssueNumber, f.Revision)
		if err != nil {
			return ErrAdmissionFeedback
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return ErrAdmissionFeedback
		}
		found = true
		return nil
	})
	if err != nil {
		return AdmissionFeedback{}, false, ErrAdmissionFeedback
	}
	if !found {
		return AdmissionFeedback{}, false, nil
	}
	return f, true, nil
}

// AdmissionFeedbackLive is the write fence: the row is still in intent and
// still current. The sender checks it immediately before the forge call.
func (db *DB) AdmissionFeedbackLive(ctx context.Context, f AdmissionFeedback) (bool, error) {
	if !f.valid() {
		return false, ErrAdmissionFeedback
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "release-manager") != nil {
		return false, ErrAdmissionFeedback
	}
	var live bool
	if err := db.Pool.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM admission_feedback f
 WHERE f.repository=$1 AND f.issue_number=$2 AND f.revision=$3 AND f.state='intent' AND `+admissionFeedbackCurrent+`)`, f.Repository, f.IssueNumber, f.Revision).Scan(&live); err != nil {
		return false, ErrAdmissionFeedback
	}
	return live, nil
}

// FinishAdmissionFeedback records a send's outcome exactly once from intent:
// "sent" with the ID of the posted comment, "uncertain" (the forge call may
// have happened) or "superseded" (the write fence stopped it before any
// forge call). Each needs no comment ID except sent.
func (db *DB) FinishAdmissionFeedback(ctx context.Context, f AdmissionFeedback, state string, commentID int64) error {
	if !f.valid() || (state == "sent") != (commentID > 0) || commentID < 0 {
		return ErrAdmissionFeedback
	}
	switch state {
	case "sent", "uncertain", "superseded":
	default:
		return ErrAdmissionFeedback
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "release-manager") != nil {
		return ErrAdmissionFeedback
	}
	var id any
	if commentID > 0 {
		id = commentID
	}
	result, err := db.Pool.ExecContext(ctx, `UPDATE admission_feedback SET state=$4,comment_id=$5,finished_at=clock_timestamp()
 WHERE repository=$1 AND issue_number=$2 AND revision=$3 AND state='intent'`, f.Repository, f.IssueNumber, f.Revision, state, id)
	if err != nil {
		return ErrAdmissionFeedback
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return ErrAdmissionFeedback
	}
	return nil
}
