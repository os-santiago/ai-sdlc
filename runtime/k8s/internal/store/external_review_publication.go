package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
)

// externalReviewBinding is the part of a signed publication command that
// names an external review repair round (publication.Command.ExternalReview).
// The store reads only these fields; the publication flow verifies the whole
// signed command before any effect.
type externalReviewBinding struct {
	ExternalReview *struct {
		RoundID       string `json:"roundID"`
		PublicationID string `json:"publicationID"`
		ParentHeadSHA string `json:"parentHeadSHA"`
	} `json:"externalReview"`
}

// republishBinding returns the round binding of a publication payload, and
// whether the payload names one.
func republishBinding(payload []byte) (roundID, publicationID, parent string, ok bool) {
	var b externalReviewBinding
	if json.Unmarshal(payload, &b) != nil || b.ExternalReview == nil {
		return "", "", "", false
	}
	r := b.ExternalReview
	return r.RoundID, r.PublicationID, r.ParentHeadSHA, true
}

// ExternalRepublishTarget is everything the release manager re-reads before
// each republish effect: the live round, the child the round derived, the
// original publication's branch and pull request, and the head the repaired
// commit must fast-forward from.
type ExternalRepublishTarget struct {
	RoundID, PublicationID string
	Round                  int
	Lineage                []byte
	DeadlineAt             time.Time
	StartCandidateID       string
	Branch                 string
	PullRequest            int
	// ParentHeadSHA is the publication's head (round 1) or the previous
	// pushed round's result.
	ParentHeadSHA string
}

// ReadExternalRepublishTarget returns the republish target of the round that
// derived candidate. It refuses unless the round is planned, handed off and
// before its deadline; the candidate is the round's derived child; every
// earlier round of the publication was pushed, in order; and no merge request
// of the publication was sent (a merged or merging pull request is never
// moved).
func (db *DB) ReadExternalRepublishTarget(ctx context.Context, roundID, candidateID string) (ExternalRepublishTarget, error) {
	if !externalRoundID.MatchString(roundID) || !publicationCandidate.MatchString(candidateID) {
		return ExternalRepublishTarget{}, ErrExternalReview
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var t ExternalRepublishTarget
	e := db.WithTx(ctx, func(tx *sql.Tx) error {
		if AssertComponent(ctx, tx, "release-manager") != nil {
			return ErrExternalReview
		}
		var lineageDigest string
		var mergeSent bool
		if tx.QueryRowContext(ctx, `SELECT r.id,r.publication_id,r.round,r.lineage,r.lineage_sha256,r.deadline_at,x.start_candidate_id,
 EXISTS(SELECT 1 FROM merge_requests m WHERE m.publication_id=r.publication_id AND m.reason<>'not-sent')
 FROM external_review_rounds r JOIN external_repair_executions x ON x.round_id=r.id
 WHERE r.id=$1 AND x.child_request_id=$2 AND r.state='planned' AND r.handoff_id IS NOT NULL AND r.deadline_at>clock_timestamp()`, roundID, candidateID).Scan(
			&t.RoundID, &t.PublicationID, &t.Round, &t.Lineage, &lineageDigest, &t.DeadlineAt, &t.StartCandidateID, &mergeSent) != nil {
			return ErrExternalReview
		}
		if mergeSent || authority.Digest(t.Lineage) != lineageDigest {
			return ErrExternalReview
		}
		fact, e := readPublishedRecord(ctx, tx, t.PublicationID)
		if e != nil {
			return ErrExternalReview
		}
		var proof PublicationProof
		if authority.DecodeStrict(fact.Proof, &proof) != nil {
			return ErrExternalReview
		}
		chain, e := externalReviewChain(ctx, tx, t.PublicationID, proof.CommitSHA, "")
		if e != nil || len(chain.pushed) != t.Round-1 {
			return ErrExternalReview
		}
		t.Branch, t.PullRequest, t.ParentHeadSHA = proof.Branch, proof.PullRequest, chain.head
		return nil
	})
	if e != nil {
		return ExternalRepublishTarget{}, ErrExternalReview
	}
	return t, nil
}

// externalChain is a publication's pushed rounds, in order, and the head and
// tree they end at.
type externalChain struct {
	pushed     []string
	head, tree string
}

// externalReviewChain walks a publication's rounds from its published head:
// the pushed rounds must be the rounds 1..k, each fast-forwarding from the
// head before it (its lineage parent), and no later round may be pushed. It
// returns the last pushed result (head and Git tree), or the published head
// and publishedTree when no round was pushed.
func externalReviewChain(ctx context.Context, q Querier, publicationID, publishedHead, publishedTree string) (externalChain, error) {
	rows, e := q.QueryContext(ctx, `SELECT round,state,lineage,lineage_sha256,result_head,result_tree FROM external_review_rounds WHERE publication_id=$1 ORDER BY round LIMIT 4`, publicationID)
	if e != nil {
		return externalChain{}, ErrExternalReview
	}
	defer rows.Close()
	chain := externalChain{head: publishedHead, tree: publishedTree}
	open := false
	n := 0
	for rows.Next() {
		var round int
		var state, digest, head, tree string
		var lineage []byte
		if rows.Scan(&round, &state, &lineage, &digest, &head, &tree) != nil {
			return externalChain{}, ErrExternalReview
		}
		n++
		var l struct {
			PublicationID string `json:"publicationID"`
			Round         int    `json:"round"`
			ParentHeadSHA string `json:"parentHeadSHA"`
		}
		if round != n || authority.Digest(lineage) != digest || json.Unmarshal(lineage, &l) != nil || l.PublicationID != publicationID || l.Round != round {
			return externalChain{}, ErrExternalReview
		}
		if state != "pushed" {
			open = true
			continue
		}
		// A pushed round after an unpushed one, or one that does not
		// fast-forward from the head before it, breaks the chain.
		if open || l.ParentHeadSHA != chain.head || !modelSHA.MatchString(head) || !modelSHA.MatchString(tree) || head == chain.head {
			return externalChain{}, ErrExternalReview
		}
		chain.pushed = append(chain.pushed, head)
		chain.head, chain.tree = head, tree
	}
	if rows.Err() != nil || n > 3 {
		return externalChain{}, ErrExternalReview
	}
	return chain, nil
}

// ExternalReviewMergeHead returns the head and tree a publication's merge
// must expect: the last pushed external review round's result, whose parent
// chain leads back to the published head, or the published head and tree
// when no round was pushed. No other head is ever returned.
func (db *DB) ExternalReviewMergeHead(ctx context.Context, publicationID, publishedHead, publishedTree string) (string, string, error) {
	if !publicationIDPattern.MatchString(publicationID) || !modelSHA.MatchString(publishedHead) || !modelSHA.MatchString(publishedTree) {
		return "", "", ErrExternalReview
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "release-manager") != nil {
		return "", "", ErrExternalReview
	}
	chain, e := externalReviewChain(ctx, db.Pool, publicationID, publishedHead, publishedTree)
	if e != nil {
		return "", "", e
	}
	return chain.head, chain.tree, nil
}

// FinishRepublication records a republish's proof and, in the same
// transaction, the round as pushed with its result head and Git tree. It
// requires exactly the effects tree, commit and republish, all acknowledged
// and agreeing with the proof, the round still planned, handed off and before
// its deadline, and the publication request still claimed by c. No published
// record is created: the merge of the original publication expects the
// round's result instead (ExternalReviewMergeHead).
func (db *DB) FinishRepublication(ctx context.Context, c PublicationClaim, proof []byte, roundID string) error {
	var p PublicationProof
	if len(proof) > 32768 || authority.DecodeStrict(proof, &p) != nil || p.Version != "ai-sdlc.publication-proof/v1" || p.PublicationID != c.ID || p.PlanSHA256 != c.PlanDigest || !modelDigest.MatchString(p.EffectsSHA256) || p.MergeAuthorized || p.DeploymentAuthorized || !externalRoundID.MatchString(roundID) {
		return ErrExecution
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return db.WithTx(ctx, func(tx *sql.Tx) error {
		if lockPublication(ctx, tx, c) != nil {
			return ErrExecution
		}
		var payload []byte
		if tx.QueryRowContext(ctx, `SELECT payload FROM publication_requests WHERE id=$1`, c.ID).Scan(&payload) != nil {
			return ErrExecution
		}
		bound, _, _, ok := republishBinding(payload)
		if !ok || bound != roundID {
			return ErrExecution
		}
		effects, e := readPublicationEffects(ctx, tx, c.ID)
		if e != nil || len(effects) != 3 {
			return ErrExecution
		}
		raw, _ := json.Marshal(effects)
		if authority.Digest(raw) != p.EffectsSHA256 {
			return ErrExecution
		}
		for i, kind := range []string{"tree", "commit", "republish"} {
			if effects[i].Kind != kind || effects[i].Receipt.Observed {
				return ErrExecution
			}
		}
		tree, commit, moved := effects[0].Receipt, effects[1].Receipt, effects[2].Receipt
		if commit.SHA != moved.SHA || commit.SHA != p.CommitSHA || moved.Branch != p.Branch || moved.PullRequest != p.PullRequest {
			return ErrExecution
		}
		result, e := tx.ExecContext(ctx, `UPDATE external_review_rounds r SET state='pushed',result_head=$2,result_tree=$3,republication_id=$4,finished_at=clock_timestamp()
 FROM external_repair_executions x, publication_requests q
 WHERE r.id=$1 AND x.round_id=r.id AND q.id=$4 AND q.candidate_id=x.child_request_id
 AND r.state='planned' AND r.handoff_id IS NOT NULL AND r.deadline_at>clock_timestamp()`, roundID, commit.SHA, tree.SHA, c.ID)
		if e != nil {
			return ErrExecution
		}
		if n, e := result.RowsAffected(); e != nil || n != 1 {
			return ErrExecution
		}
		result, e = tx.ExecContext(ctx, `UPDATE publication_requests SET state='published',proof=$2 WHERE id=$1 AND state='claimed' AND claim_token=$3 AND expires_at>clock_timestamp() AND claim_until>clock_timestamp()`, c.ID, proof, c.Token)
		if e != nil {
			return ErrExecution
		}
		if n, e := result.RowsAffected(); e != nil || n != 1 {
			return ErrExecution
		}
		return checkPublicationTime(ctx, tx, c)
	})
}

// republishTarget reads the branch and pull request of the publication a
// republish payload's round belongs to (for receipt checks in the journal).
func republishTarget(ctx context.Context, tx *sql.Tx, payload []byte) (branch string, pullRequest int, parent string, ok bool) {
	_, publicationID, parent, bound := republishBinding(payload)
	if !bound || !publicationIDPattern.MatchString(publicationID) || !modelSHA.MatchString(parent) {
		return "", 0, "", false
	}
	fact, e := readPublishedRecord(ctx, tx, publicationID)
	if e != nil {
		return "", 0, "", false
	}
	var proof PublicationProof
	if authority.DecodeStrict(fact.Proof, &proof) != nil {
		return "", 0, "", false
	}
	return proof.Branch, proof.PullRequest, parent, true
}

// ExternalReviewRoundCandidates returns, for a pushed round, the candidate it
// started from and the repaired candidate it republished.
func (db *DB) ExternalReviewRoundCandidates(ctx context.Context, roundID string) (string, string, error) {
	if !externalRoundID.MatchString(roundID) {
		return "", "", ErrExternalReview
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "release-manager") != nil {
		return "", "", ErrExternalReview
	}
	var start, child string
	if db.Pool.QueryRowContext(ctx, `SELECT x.start_candidate_id,x.child_request_id FROM external_review_rounds r
 JOIN external_repair_executions x ON x.round_id=r.id JOIN publication_requests q ON q.id=r.republication_id AND q.candidate_id=x.child_request_id
 WHERE r.id=$1 AND r.state='pushed' AND q.state='published'`, roundID).Scan(&start, &child) != nil {
		return "", "", ErrExternalReview
	}
	return start, child, nil
}
