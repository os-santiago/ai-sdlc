package store

import (
	"context"
	"database/sql"
	"strings"
	"time"
)

type MergeSelection struct {
	AuthorityRevision, IntakeConfiguration, ExecutionProfile, ReviewProfile, ReviewConfiguration string
	// RecipeRevision is the current verification recipe revision. A fact
	// whose verification command was signed under another one (before an
	// upgrade that changed the rules) can never pass the proof check, so
	// selecting it would block every later publication.
	RecipeRevision string
	// Repository is the signed policy's repository (issue #1641). The merge
	// loop's own selection is already bound to it through the authority
	// revision; the stranding journal (ObserveMergeStrandings,
	// BeginMergeSupersession, MergeSupersessionLive) and the retired branch
	// journal read only this repository's rows, so after a repository
	// rotation another repository's publications are never observed,
	// superseded or written to with this repository's forge client.
	Repository string
}

// MaxMergeRotation bounds the publications a caller may park in one
// selection.
const MaxMergeRotation = 256

// MergeRotation orders selection so one waiting publication cannot hold every
// later one. After names the publication the previous poll selected:
// selection takes the next eligible publication after it in publication order
// (published_at, then ID) and wraps around to the oldest, so every eligible
// publication is reached in turn however many there are. An After that is not
// a published record is ignored. Parked publications (for example one whose
// pull request was closed) are not selected. The zero rotation selects the
// oldest publication, as before.
type MergeRotation struct {
	After  string
	Parked []string
}

func (r MergeRotation) parked() (string, bool) {
	if len(r.Parked) > MaxMergeRotation || (r.After != "" && !publicationIDPattern.MatchString(r.After)) {
		return "", false
	}
	for _, id := range r.Parked {
		if !publicationIDPattern.MatchString(id) {
			return "", false
		}
	}
	// IDs are validated to [a-z0-9-], so the array literal needs no quoting.
	return "{" + strings.Join(r.Parked, ",") + "}", true
}

// mergeRotationOrder is the parked filter and wrap-around order of
// selection over published_records f, for the cursor and parked-array
// parameters: publications after the cursor in (published_at, publication_id)
// order first, then from the oldest; an unknown cursor compares as NULL for
// every row and leaves publication order.
func mergeRotationOrder(after, parked string) string {
	return `NOT (f.publication_id = ANY(` + parked + `::text[]))
 ORDER BY (f.published_at, f.publication_id) <= ((SELECT c.published_at FROM published_records c WHERE c.publication_id=` + after + `), ` + after + `::text),
  f.published_at, f.publication_id`
}

// mergeSelectionFrom joins a published record (f) to everything the merge
// selection reads: its publication (p), generation (e), passed review (r),
// verification (v), work item (w) and the issue's current intake head (h)
// and revision (i). Only the issue's current intake generation joins.
const mergeSelectionFrom = `FROM published_records f
 JOIN publication_requests p ON p.id=f.publication_id
 JOIN execution_requests e ON e.id=p.candidate_id
 JOIN review_runs r ON r.id=p.review_id
 JOIN verification_requests v ON v.id=p.verification_id
 JOIN work_items w ON w.uuid=e.work_item_uuid
 JOIN intake_heads h ON h.repository=e.repository
  AND h.issue_number=(convert_from(e.payload,'UTF8')::jsonb->>'issueNumber')::integer
  AND h.generation=(convert_from(e.payload,'UTF8')::jsonb->>'generation')::bigint
 JOIN intake_revisions i ON i.repository=h.repository AND i.issue_number=h.issue_number AND i.generation=h.generation`

// mergeSelectionBase is the part of the merge selection that does not
// depend on the installation's configuration: a published publication of a
// running work item with a passed, cleaned-up review.
const mergeSelectionBase = `p.state='published' AND r.state='passed' AND r.cleanup_state='complete' AND w.status='running'`

// mergeSelectionMatches is the part that does: the generation, review and
// verification were recorded under the current authority ($1), intake
// configuration ($2), execution profile ($3), review profile ($4), review
// configuration ($5, which binds the worker and mailbox images) and
// verification recipe ($6). A publication that meets mergeSelectionBase but
// not this is stranded (mergeStrandingReason).
const mergeSelectionMatches = `e.authority_revision=$1 AND i.config_digest=$2
  AND convert_from(e.payload,'UTF8')::jsonb->>'profileSHA256'=$3
  AND r.profile_digest=$4 AND r.configuration_digest=$5
  AND convert_from(v.payload,'UTF8')::jsonb->>'recipeRevision'=$6`

// NextMergePublication selects the oldest eligible publication. It is
// NextRotatedMergePublication with an empty rotation.
func (db *DB) NextMergePublication(ctx context.Context, selection MergeSelection) (string, error) {
	return db.NextRotatedMergePublication(ctx, selection, MergeRotation{})
}

// NextRotatedMergePublication selects a historical publication without any merge
// attempt, or whose every attempt failed "not-sent" (provably nothing sent),
// fewer than MergeAttempts times and with the last command expired at least
// the scheduled wait (MergeRetryWaits) ago. It never queues authority, replays a signed command or selects a
// publication with a queued, claimed, merged, uncertain or expired attempt.
// Among eligible publications it takes the first after rotation.After in
// publication order, wrapping around, and skips parked ones.
func (db *DB) NextRotatedMergePublication(ctx context.Context, selection MergeSelection, rotation MergeRotation) (string, error) {
	parked, ok := rotation.parked()
	if !ok {
		return "", ErrExecution
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	for _, value := range []string{selection.AuthorityRevision, selection.IntakeConfiguration, selection.ExecutionProfile, selection.ReviewProfile, selection.ReviewConfiguration, selection.RecipeRevision} {
		if !modelDigest.MatchString(value) {
			return "", ErrExecution
		}
	}
	if AssertComponent(ctx, db.Pool, "release-manager") != nil {
		return "", ErrExecution
	}
	var id string
	e := db.Pool.QueryRowContext(ctx, `SELECT f.publication_id `+mergeSelectionFrom+`
 WHERE `+mergeSelectionBase+` AND `+mergeSelectionMatches+`
  AND `+mergeAttemptAllowed("f.publication_id")+`
  AND `+mergeRotationOrder("$7", "$8")+` LIMIT 1`, selection.AuthorityRevision, selection.IntakeConfiguration, selection.ExecutionProfile, selection.ReviewProfile, selection.ReviewConfiguration, selection.RecipeRevision, rotation.After, parked).Scan(&id)
	if e == sql.ErrNoRows {
		return "", nil
	}
	if e != nil {
		return "", observationError(e)
	}
	return id, nil
}
