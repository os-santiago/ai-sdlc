package store

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Stranding reasons (migration 0084): the first part of the merge selection
// (mergeSelectionMatches) a stranded publication no longer meets, in this
// order. The set is closed; logs, metrics and flow events use these names.
const (
	StrandedAuthority           = "authority"
	StrandedIntake              = "intake"
	StrandedExecutionProfile    = "execution-profile"
	StrandedReviewProfile       = "review-profile"
	StrandedReviewConfiguration = "review-configuration"
	StrandedRecipe              = "recipe"
	// StrandedRetried (migration 0089, issue #1587) is not a configuration
	// reason: the publication's issue was delivered again (a retry records
	// a new intake generation) and a newer generation of the same issue has
	// published its own pull request, which replaces this one.
	StrandedRetried = "retried"
)

// StrandingReasons is the closed reason set, in evaluation order. A
// publication is stranded for a configuration reason only while it is its
// issue's current generation, and retried only while it is not, so the two
// never apply to the same publication at once.
var StrandingReasons = []string{StrandedAuthority, StrandedIntake, StrandedExecutionProfile, StrandedReviewProfile, StrandedReviewConfiguration, StrandedRecipe, StrandedRetried}

// Supersession outcomes (FinishMergeSupersession).
const (
	SupersessionNotSent    = "stranded"
	SupersessionSuperseded = "superseded"
	SupersessionMerged     = "merged"
	SupersessionUncertain  = "uncertain"
)

// StrandingSettle is how long a publication stays stranded before the
// release manager supersedes its pull request. It leaves an operator who
// upgraded by mistake time to roll back (the row is removed while it is
// only stranded and the publication becomes selectable again) and outlasts
// a rolling restart, at the cost of delivering the issue again that much
// later.
const StrandingSettle = 30 * time.Minute

// SupersessionIntentAge bounds one supersession send (two forge requests of
// at most 25 s each, mergewriter.RequestTimeout, plus the fences); an older intent is swept uncertain
// (ObserveMergeStrandings, DisconnectRepository) and no longer counted by
// repository quiescence (issue #1761).
const SupersessionIntentAge = 10 * time.Minute

// SupersessionRetry is how long a supersession that sent nothing waits
// before it is tried again; meanwhile other stranded publications are
// superseded first.
const SupersessionRetry = 10 * time.Minute

// maxStrandingReports bounds the newly stranded publications one
// observation returns (and the release manager logs); the rest are
// returned by the next observations.
const maxStrandingReports = 16

// MergeStranding is one recorded stranded publication: its pull request
// and publication branch (from the publication proof), the issue it
// addresses and the reason it is stranded. Replacement is set only by
// BeginMergeSupersession, and only for StrandedRetried: the pull request of
// the newest published generation of the same issue, which the supersession
// comment links.
type MergeStranding struct {
	PublicationID string
	Repository    string
	Issue         int
	PullRequest   int
	Branch        string
	Reason        string
	State         string
	Replacement   int
}

var strandingBranch = regexp.MustCompile(`^ai-sdlc/issue-([1-9][0-9]{0,9})-[a-f0-9]{32}$`)

func (s MergeStranding) valid() bool {
	match := strandingBranch.FindStringSubmatch(s.Branch)
	return publicationIDPattern.MatchString(s.PublicationID) && laneRepository.MatchString(s.Repository) && s.Issue >= 1 &&
		s.PullRequest >= 1 && len(match) == 2 && match[1] == strconv.Itoa(s.Issue) && validStrandingReason(s.Reason) &&
		(s.Reason == StrandedRetried) == (s.Replacement >= 1) && s.Replacement != s.PullRequest
}

func validStrandingReason(reason string) bool {
	for _, r := range StrandingReasons {
		if r == reason {
			return true
		}
	}
	return false
}

// mergeStillOpen holds while publication f may still be merged by the
// merge loop, whatever the retry wait: no merge request is queued, claimed,
// merged or terminally failed, and fewer than MergeAttempts were made (an
// infrastructure re-run record is not an attempt), as the intake's
// awaiting-merge lane predicate reads it.
var mergeStillOpen = `NOT EXISTS(SELECT 1 FROM merge_requests m WHERE m.publication_id=f.publication_id
   AND (m.state IN ('queued','claimed','merged') OR (m.state='failed' AND m.reason NOT IN (` + mergeOpenReasons + `))))
  AND (SELECT count(*) FROM merge_requests m WHERE m.publication_id=f.publication_id AND m.reason<>'` + MergeRequiredCheckInfraRetry + `')<` + strconv.Itoa(MergeAttempts)

// mergeStrandingReason is the first unmet part of mergeSelectionMatches,
// or NULL when the publication is selectable. A missing payload field
// counts as a mismatch.
const mergeStrandingReason = `CASE WHEN e.authority_revision IS DISTINCT FROM $1 THEN 'authority'
  WHEN i.config_digest IS DISTINCT FROM $2 THEN 'intake'
  WHEN convert_from(e.payload,'UTF8')::jsonb->>'profileSHA256' IS DISTINCT FROM $3 THEN 'execution-profile'
  WHEN r.profile_digest IS DISTINCT FROM $4 THEN 'review-profile'
  WHEN r.configuration_digest IS DISTINCT FROM $5 THEN 'review-configuration'
  WHEN convert_from(v.payload,'UTF8')::jsonb->>'recipeRevision' IS DISTINCT FROM $6 THEN 'recipe' END`

// configurationStranded selects the publications of the policy repository
// ($7) the merge loop will never select under selection ($1..$6) although
// nothing else ends them: they meet mergeSelectionBase, may still be merged
// (mergeStillOpen) and are the issue's current generation, but not
// mergeSelectionMatches. Each row has the publication, repository, issue,
// generation, pull request, branch, reason and a NULL replacement. Another
// repository's publication is never stranded here (issue #1641): after a
// repository rotation its authority revision differs from the current one,
// yet it is not stranded, only out of this installation's scope.
var configurationStranded = `SELECT f.publication_id, e.repository, h.issue_number, h.generation,
  (convert_from(f.proof,'UTF8')::jsonb->>'pullRequest')::integer AS pull_request,
  convert_from(f.proof,'UTF8')::jsonb->>'branch' AS branch,
  ` + mergeStrandingReason + ` AS reason, NULL::integer AS replacement
 ` + configurationScope

// configurationScope is the selection-independent part of
// configurationStranded: the publications of the policy repository ($7)
// the merge loop may still merge (mergeSelectionBase, mergeStillOpen, the
// issue's current generation). Any change of the selection strands exactly
// these, so the upgrade preflight reads the same text
// (InspectStrandingCandidates, issue #1674).
var configurationScope = mergeSelectionFrom + `
 WHERE e.repository=$7 AND ` + mergeSelectionBase + ` AND ` + mergeStillOpen

// retriedPublications selects the publications a retry left behind (issue
// #1587): a published publication that is no longer its issue's current
// intake generation, while a newer generation of the same repository and
// issue has published its own pull request (replacement, the newest one).
// It is never merged, by the merge loop (which selects only the current
// generation) or outside it, and none of its merge requests is queued,
// claimed or of unknown outcome, so closing its pull request cannot race a
// merge or a merge reconciliation. The work item's state does not matter: a
// merge-stage stop such as required-check-failed ends it. It reads no
// configuration, so the supersession is the same under any selection; it is
// bound to the policy repository ($7) only, as configurationStranded is.
var retriedPublications = `SELECT f.publication_id, e.repository,
  (convert_from(e.payload,'UTF8')::jsonb->>'issueNumber')::integer AS issue_number,
  (convert_from(e.payload,'UTF8')::jsonb->>'generation')::bigint AS generation,
  (convert_from(f.proof,'UTF8')::jsonb->>'pullRequest')::integer AS pull_request,
  convert_from(f.proof,'UTF8')::jsonb->>'branch' AS branch,
  '` + StrandedRetried + `' AS reason,
  (SELECT (convert_from(nf.proof,'UTF8')::jsonb->>'pullRequest')::integer FROM published_records nf
    JOIN publication_requests np ON np.id=nf.publication_id JOIN execution_requests ne ON ne.id=np.candidate_id
   WHERE np.state='published' AND ne.repository=e.repository
    AND (convert_from(ne.payload,'UTF8')::jsonb->>'issueNumber')::integer=(convert_from(e.payload,'UTF8')::jsonb->>'issueNumber')::integer
    AND (convert_from(ne.payload,'UTF8')::jsonb->>'generation')::bigint>(convert_from(e.payload,'UTF8')::jsonb->>'generation')::bigint
   ORDER BY (convert_from(ne.payload,'UTF8')::jsonb->>'generation')::bigint DESC, nf.published_at DESC, nf.publication_id DESC LIMIT 1) AS replacement
 FROM published_records f
 JOIN publication_requests p ON p.id=f.publication_id
 JOIN execution_requests e ON e.id=p.candidate_id
 WHERE p.state='published' AND e.repository=$7
  AND NOT EXISTS(SELECT 1 FROM intake_heads h WHERE h.repository=e.repository
   AND h.issue_number=(convert_from(e.payload,'UTF8')::jsonb->>'issueNumber')::integer
   AND h.generation=(convert_from(e.payload,'UTF8')::jsonb->>'generation')::bigint)
  AND NOT EXISTS(SELECT 1 FROM merge_requests m WHERE m.publication_id=f.publication_id
   AND (m.state IN ('queued','claimed','merged') OR m.reason='uncertain'
    OR EXISTS(SELECT 1 FROM merge_effects x WHERE x.request_id=m.id AND x.not_sent_at IS NULL)))`

// strandedPublications is every stranded publication of the policy
// repository ($7): the configuration strandings under selection ($1..$6)
// and the retried publications. Each row
// has the publication, repository, issue, generation, pull request, branch,
// reason and replacement (set only for a retried one, and never its own pull
// request).
var strandedPublications = `SELECT * FROM (` + configurationStranded + `
 UNION ALL ` + retriedPublications + `) s
 WHERE s.reason IS NOT NULL AND s.pull_request BETWEEN 1 AND 2147483647 AND s.branch ~ '^ai-sdlc/issue-[1-9][0-9]{0,9}-[a-f0-9]{32}$'
  AND (s.reason='` + StrandedRetried + `') = (s.replacement IS NOT NULL)
  AND (s.replacement IS NULL OR (s.replacement BETWEEN 1 AND 2147483647 AND s.replacement<>s.pull_request))`

func (selection MergeSelection) args() ([]any, bool) {
	values := []string{selection.AuthorityRevision, selection.IntakeConfiguration, selection.ExecutionProfile, selection.ReviewProfile, selection.ReviewConfiguration, selection.RecipeRevision}
	args := make([]any, 0, len(values))
	for _, value := range values {
		if !modelDigest.MatchString(value) {
			return nil, false
		}
		args = append(args, value)
	}
	return args, true
}

// strandingArgs are the stranding journal's arguments: the selection
// ($1..$6) and the policy repository ($7). A selection without a valid
// repository selects nothing: the journal never reads every repository.
func (selection MergeSelection) strandingArgs() ([]any, bool) {
	args, ok := selection.args()
	if !ok || !laneRepository.MatchString(selection.Repository) {
		return nil, false
	}
	return append(args, selection.Repository), true
}

// ObserveMergeStrandings records which publications are stranded under the
// release manager's current selection, in one transaction: it sweeps
// supersession intents older than SupersessionIntentAge to uncertain,
// removes the rows still only stranded whose publication is no longer
// stranded (selectable again after a rollback, merged, withdrawn or no
// longer the issue's current generation), records each newly stranded
// publication and updates the reason and observation time of the others.
// It returns the stranded publications whose reason was not reported yet
// (newly stranded or stranded for another reason), oldest first, at most
// maxStrandingReports, and marks them reported, so the caller reports each
// once rather than on every poll, and a larger set over several polls. It
// reads and writes only the policy repository's rows (selection.Repository):
// another repository's records stay as they were until that repository is
// connected again or disconnected (DisconnectRepository).
func (db *DB) ObserveMergeStrandings(ctx context.Context, selection MergeSelection) ([]MergeStranding, error) {
	args, ok := selection.strandingArgs()
	if !ok || db == nil {
		return nil, ErrExecution
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var reported []MergeStranding
	err := db.WithTx(ctx, func(tx *sql.Tx) error {
		reported = nil
		if err := AssertComponent(ctx, tx, "release-manager"); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE merge_strandings SET state='uncertain',finished_at=clock_timestamp()
 WHERE repository=$1 AND state='intent' AND started_at<=clock_timestamp()-interval '`+strconv.Itoa(int(SupersessionIntentAge/time.Second))+` seconds'`, selection.Repository); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM merge_strandings m WHERE m.state='stranded' AND m.repository=$7
 AND NOT EXISTS(SELECT 1 FROM (`+strandedPublications+`) s WHERE s.publication_id=m.publication_id)`, args...); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO merge_strandings AS m(publication_id,repository,issue_number,generation,pull_request,branch,reason)
 SELECT publication_id,repository,issue_number,generation,pull_request,branch,reason FROM (`+strandedPublications+`) s
 ON CONFLICT(publication_id) DO UPDATE SET reason=EXCLUDED.reason,observed_at=GREATEST(clock_timestamp(),m.first_observed_at)
  WHERE m.state='stranded'`, args...); err != nil {
			return err
		}
		var err error
		reported, err = reportStrandings(ctx, tx, selection.Repository, maxStrandingReports)
		return err
	})
	if err != nil {
		return nil, observationError(err)
	}
	return reported, nil
}

// reportStrandings marks at most limit stranded rows of repository whose
// reason was not reported yet as reported, oldest first, and returns them
// ordered by publication. A row left over is returned by a later call.
func reportStrandings(ctx context.Context, tx *sql.Tx, repository string, limit int) ([]MergeStranding, error) {
	rows, err := tx.QueryContext(ctx, `UPDATE merge_strandings m SET reported_reason=m.reason
 WHERE m.publication_id IN (SELECT c.publication_id FROM merge_strandings c WHERE c.state='stranded' AND c.repository=$2 AND c.reported_reason IS DISTINCT FROM c.reason
   ORDER BY c.first_observed_at, c.publication_id LIMIT $1)
 RETURNING m.publication_id,m.repository,m.issue_number,m.pull_request,m.branch,m.reason,m.state`, limit, repository)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var reported []MergeStranding
	for rows.Next() {
		var s MergeStranding
		if err := rows.Scan(&s.PublicationID, &s.Repository, &s.Issue, &s.PullRequest, &s.Branch, &s.Reason, &s.State); err != nil {
			return nil, err
		}
		reported = append(reported, s)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(reported, func(i, j int) bool { return reported[i].PublicationID < reported[j].PublicationID })
	return reported, nil
}

// ErrSupersession never carries driver errors or row contents.
var ErrSupersession = errors.New("merge supersession journal denied")

// BeginMergeSupersession moves the oldest publication stranded for at least
// StrandingSettle (a retried one at once: its replacement is already
// published and no rollback makes it selectable again), still stranded under
// selection, not waiting for a retry (SupersessionRetry) and with no external
// review round in progress (it may still push to the pull request), to
// intent, and returns it with its replacement pull request when it is
// retried; ok is false when there is none. The caller must check
// MergeSupersessionLive immediately before each forge request and record
// the outcome with FinishMergeSupersession. Only a publication of the policy
// repository (selection.Repository) is ever begun.
func (db *DB) BeginMergeSupersession(ctx context.Context, selection MergeSelection) (MergeStranding, bool, error) {
	args, ok := selection.strandingArgs()
	if !ok || db == nil {
		return MergeStranding{}, false, ErrSupersession
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var s MergeStranding
	found := false
	err := db.WithTx(ctx, func(tx *sql.Tx) error {
		found = false
		if err := AssertComponent(ctx, tx, "release-manager"); err != nil {
			return err
		}
		err := tx.QueryRowContext(ctx, `UPDATE merge_strandings m SET state='intent',started_at=clock_timestamp(),retry_at=NULL
 WHERE m.publication_id=(SELECT c.publication_id FROM merge_strandings c WHERE c.state='stranded' AND c.repository=$7
   AND (c.retry_at IS NULL OR c.retry_at<=clock_timestamp())
   AND (c.reason='`+StrandedRetried+`' OR c.first_observed_at<=clock_timestamp()-interval '`+strconv.Itoa(int(StrandingSettle/time.Second))+` seconds')
   AND EXISTS(SELECT 1 FROM (`+strandedPublications+`) s WHERE s.publication_id=c.publication_id AND s.pull_request=c.pull_request AND s.branch=c.branch AND s.reason=c.reason)
   AND NOT EXISTS(SELECT 1 FROM external_review_rounds o WHERE o.publication_id=c.publication_id AND o.state='planned')
   ORDER BY c.first_observed_at, c.publication_id LIMIT 1 FOR UPDATE SKIP LOCKED)
  AND m.state='stranded'
 RETURNING m.publication_id,m.repository,m.issue_number,m.pull_request,m.branch,m.reason,m.state,
  COALESCE((SELECT s.replacement FROM (`+strandedPublications+`) s WHERE s.publication_id=m.publication_id),0)`, args...).Scan(&s.PublicationID, &s.Repository, &s.Issue, &s.PullRequest, &s.Branch, &s.Reason, &s.State, &s.Replacement)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if !s.valid() || s.Repository != selection.Repository {
			return ErrSupersession
		}
		found = true
		return nil
	})
	if err != nil {
		return MergeStranding{}, false, ErrSupersession
	}
	return s, found, nil
}

// replacementArg is the replacement as a query argument: NULL for none.
func replacementArg(replacement int) any {
	if replacement == 0 {
		return nil
	}
	return replacement
}

// MergeSupersessionLive is the write fence of a supersession: the row is
// still in an intent started within its send bound (SupersessionIntentAge
// less FeedbackSendWindow, feedbackSendable: repository quiescence counts the
// intent until its forge request has ended) and its publication is still stranded under
// selection, with the same pull request and branch, for the same reason the
// intent was begun for and, for a retried publication, with the same
// replacement (NULL-safe: a configuration stranding has none). A
// configuration intent whose publication became retried, or a retried one
// whose replacement changed, is no longer live: the forge checks were made
// for the intent's reason and replacement only. An intent of another
// repository than the policy's (a rotation during the send) is refused.
func (db *DB) MergeSupersessionLive(ctx context.Context, selection MergeSelection, s MergeStranding) (bool, error) {
	args, ok := selection.strandingArgs()
	if !ok || db == nil || !s.valid() || s.Repository != selection.Repository {
		return false, ErrSupersession
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "release-manager") != nil {
		return false, ErrSupersession
	}
	var live bool
	err := db.Pool.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM merge_strandings m WHERE m.publication_id=$8 AND m.pull_request=$9 AND m.branch=$10
 AND m.repository=$7 AND m.state='intent' AND `+feedbackSendable("m.started_at", SupersessionIntentAge)+`
 AND m.reason=$11
 AND EXISTS(SELECT 1 FROM (`+strandedPublications+`) s WHERE s.publication_id=m.publication_id AND s.pull_request=m.pull_request AND s.branch=m.branch
  AND s.reason=m.reason AND s.replacement IS NOT DISTINCT FROM $12::integer))`,
		append(args, s.PublicationID, s.PullRequest, s.Branch, s.Reason, replacementArg(s.Replacement))...).Scan(&live)
	if err != nil {
		return false, ErrSupersession
	}
	return live, nil
}

// FinishMergeSupersession records the outcome of an intent:
// SupersessionNotSent (no forge request was made: the row is stranded
// again, tried again after SupersessionRetry; refused for an intent past its
// send bound, which only ages to uncertain, issue #1761), SupersessionSuperseded (commentID is the posted comment, or 0
// when a person had already closed the pull request), SupersessionMerged
// or SupersessionUncertain. Only an intent is finished.
func (db *DB) FinishMergeSupersession(ctx context.Context, s MergeStranding, outcome string, commentID int64) error {
	if db == nil || !s.valid() || commentID < 0 || (commentID > 0 && outcome != SupersessionSuperseded) {
		return ErrSupersession
	}
	var statement string
	switch outcome {
	case SupersessionNotSent:
		statement = `UPDATE merge_strandings SET state='stranded',started_at=NULL,retry_at=clock_timestamp()+interval '` + strconv.Itoa(int(SupersessionRetry/time.Second)) + ` seconds'
 WHERE publication_id=$1 AND state='intent' AND $2::bigint IS NULL AND ` + feedbackSendable("started_at", SupersessionIntentAge)
	case SupersessionSuperseded, SupersessionMerged, SupersessionUncertain:
		// A retried pull request the release manager closed itself (a
		// comment was posted) leaves its publication branch to delete
		// (NextRetiredBranch).
		statement = `UPDATE merge_strandings SET state='` + outcome + `',comment_id=$2,finished_at=clock_timestamp(),
  branch_state=CASE WHEN '` + outcome + `'='` + SupersessionSuperseded + `' AND reason='` + StrandedRetried + `' AND $2::bigint IS NOT NULL THEN 'pending' END
 WHERE publication_id=$1 AND state='intent'`
	default:
		return ErrSupersession
	}
	var comment any
	if commentID > 0 {
		comment = commentID
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	return db.WithTx(ctx, func(tx *sql.Tx) error {
		if err := AssertComponent(ctx, tx, "release-manager"); err != nil {
			return ErrSupersession
		}
		result, err := tx.ExecContext(ctx, statement, s.PublicationID, comment)
		if err != nil {
			return ErrSupersession
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return ErrSupersession
		}
		return nil
	})
}

// StrandedIssueSuperseded reports, in the intake's recording transaction,
// whether the issue's current intake generation is exactly the generation
// of a publication the release manager superseded, while its work item
// still runs (planning has not processed a
// newer generation): the intake then records the issue again as a new
// generation under the current configuration (issue #1508). Binding the
// generation (not a time comparison) makes one supersession authorize
// exactly one re-delivery: once the next generation is recorded the head no
// longer matches, whatever timestamps concurrent transactions recorded.
// A retried supersession (StrandedRetried) never matches: its publication is
// by definition not the issue's current generation. It
// reads only the stranding record's issue, generation and state and the
// lineage columns the lane check already reads. A merge of any of the issue's work items ends
// it: the issue is done, not stranded.
func StrandedIssueSuperseded(ctx context.Context, tx *sql.Tx, repository string, issue int) (bool, error) {
	if tx == nil || !laneRepository.MatchString(repository) || issue < 1 {
		return false, ErrLaneCheck
	}
	if AssertComponent(ctx, tx, "intake") != nil {
		return false, ErrLaneCheck
	}
	var superseded bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM merge_strandings s
 JOIN publication_requests p ON p.id=s.publication_id
 JOIN execution_requests e ON e.id=p.candidate_id
 JOIN work_items w ON w.uuid=e.work_item_uuid
 JOIN intake_heads h ON h.repository=s.repository AND h.issue_number=s.issue_number AND h.generation=s.generation
 WHERE s.repository=$1 AND s.issue_number=$2 AND s.state='superseded' AND w.status='running'
  AND NOT EXISTS(SELECT 1 FROM execution_requests x JOIN publication_requests q ON q.candidate_id=x.id JOIN merge_requests m ON m.publication_id=q.id
   WHERE x.work_item_uuid=w.uuid AND (m.state='merged' OR EXISTS(SELECT 1 FROM merge_effects f WHERE f.request_id=m.id AND f.completed_at IS NOT NULL))))`,
		repository, issue).Scan(&superseded)
	if err != nil {
		return false, ErrLaneCheck
	}
	return superseded, nil
}

// StrandingInspection is what an upgrade does to the open publications of
// one repository, as the release manager selects them (issue #1674): the
// pull requests an upgrade that changes the merge selection strands
// (Candidates, inspectionScope under any selection, so a publication
// already stranded, or one whose live merge request may still lapse
// unsent, is listed too) and those the release manager supersedes
// whatever the upgrade (Superseding, retriedPublications). Every other open
// publication pull request of the repository is out of the merge loop's
// reach: an upgrade changes nothing for it. Pull request numbers only,
// ascending.
type StrandingInspection struct {
	Candidates  []int
	Superseding []int
}

// MaxStrandingInspection bounds the pull requests one inspection returns;
// a larger set is refused rather than truncated.
const MaxStrandingInspection = 1000

// inspectionScope is configurationScope widened for the upgrade preflight
// (issue #1674 audit): a publication with a queued or claimed merge request
// is out of the merge loop's reach only while that request lives. The
// expiry sweep turns a request with nothing sent into failed/not-sent, an
// open reason, and the upgrade's own release manager restart drops the
// claim, so the publication comes back into configurationScope and the
// configuration change strands it. The preflight counts it as a candidate:
// over-counting asks for an acknowledgement that may not be needed,
// under-counting would hide a real stranding. The controller's
// configurationScope is unchanged.
var inspectionScope = mergeSelectionFrom + `
 WHERE e.repository=$7 AND ` + mergeSelectionBase + ` AND (` + mergeStillOpen + `
  OR EXISTS(SELECT 1 FROM merge_requests q WHERE q.publication_id=f.publication_id AND q.state IN ('queued','claimed')))`

// strandingInspection lists inspectionScope and retriedPublications of one
// repository ($1), with the row checks strandedPublications applies.
var strandingInspection = strings.ReplaceAll(`SELECT 'candidate', c.pull_request FROM (SELECT
  (convert_from(f.proof,'UTF8')::jsonb->>'pullRequest')::integer AS pull_request,
  convert_from(f.proof,'UTF8')::jsonb->>'branch' AS branch
 `+inspectionScope+`) c
 WHERE c.pull_request BETWEEN 1 AND 2147483647 AND c.branch ~ '^ai-sdlc/issue-[1-9][0-9]{0,9}-[a-f0-9]{32}$'
 UNION ALL SELECT 'superseding', r.pull_request FROM (`+retriedPublications+`) r
 WHERE r.pull_request BETWEEN 1 AND 2147483647 AND r.branch ~ '^ai-sdlc/issue-[1-9][0-9]{0,9}-[a-f0-9]{32}$'
  AND r.replacement BETWEEN 1 AND 2147483647 AND r.replacement<>r.pull_request
 ORDER BY 2, 1`, "$7", "$1") + ` LIMIT $2`

// InspectStrandingCandidates reads, as the release manager and in one
// read-only transaction, the stranding candidates and the superseding pull
// requests of repository (StrandingInspection). It writes nothing and reads
// no other repository. Every refusal is ErrObservationUnavailable or
// ErrExecution, never a driver error or row content.
func (db *DB) InspectStrandingCandidates(ctx context.Context, repository string) (StrandingInspection, error) {
	return db.InspectStrandingCandidatesWithin(ctx, repository, MaxStrandingInspection)
}

// InspectStrandingCandidatesWithin is InspectStrandingCandidates refusing
// (ErrExecution) more than limit pull requests in all, 0 <= limit <=
// MaxStrandingInspection: a set larger than the caller reads is refused,
// never truncated.
func (db *DB) InspectStrandingCandidatesWithin(ctx context.Context, repository string, limit int) (StrandingInspection, error) {
	var report StrandingInspection
	if db == nil || !laneRepository.MatchString(repository) || limit < 0 || limit > MaxStrandingInspection {
		return report, ErrExecution
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	tx, err := db.Pool.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return report, ErrObservationUnavailable
	}
	defer tx.Rollback()
	if err := AssertComponent(ctx, tx, "release-manager"); err != nil {
		return report, ErrObservationUnavailable
	}
	rows, err := tx.QueryContext(ctx, strandingInspection, repository, limit+1)
	if err != nil {
		return report, ErrObservationUnavailable
	}
	defer rows.Close()
	report.Candidates, report.Superseding = []int{}, []int{}
	total := 0
	for rows.Next() {
		var kind string
		var pull int
		if err := rows.Scan(&kind, &pull); err != nil {
			return StrandingInspection{}, ErrObservationUnavailable
		}
		if total++; total > limit {
			return StrandingInspection{}, ErrExecution
		}
		if kind == "candidate" {
			report.Candidates = append(report.Candidates, pull)
		} else {
			report.Superseding = append(report.Superseding, pull)
		}
	}
	if rows.Err() != nil || tx.Commit() != nil {
		return StrandingInspection{}, ErrObservationUnavailable
	}
	return report, nil
}
