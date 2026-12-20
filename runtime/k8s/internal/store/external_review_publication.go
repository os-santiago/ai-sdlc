package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergegate"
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
 EXISTS(SELECT 1 FROM merge_requests m WHERE m.publication_id=r.publication_id AND m.reason NOT IN (`+mergeOpenReasons+`))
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
	published  string
}

// lineage is the head's recorded parent chain, nearest first, back to the
// published commit (mergegate.Expected.Lineage): empty when no round was
// pushed (the head is the published commit, on the base), else the previous
// pushed results and the published commit.
func (c externalChain) lineage() string {
	if len(c.pushed) == 0 {
		return ""
	}
	parents := []string{}
	for i := len(c.pushed) - 2; i >= 0; i-- {
		parents = append(parents, c.pushed[i])
	}
	return mergegate.LineageOf(append(parents, c.published))
}

// externalReviewChain walks a publication's rounds from its published head:
// the pushed rounds must be the rounds 1..k, each fast-forwarding from the
// head before it (its lineage parent) and recorded with its published
// republication of the round's child, and no later round may be pushed. It
// returns the last pushed result (head and Git tree), or the published head
// and publishedTree when no round was pushed.
func externalReviewChain(ctx context.Context, q Querier, publicationID, publishedHead, publishedTree string) (externalChain, error) {
	// A pushed round counts only with its republication: a published
	// publication request for the child generation the round derived.
	rows, e := q.QueryContext(ctx, `SELECT r.round,r.state,r.lineage,r.lineage_sha256,r.result_head,r.result_tree,
 EXISTS(SELECT 1 FROM publication_requests p JOIN external_repair_executions x ON x.child_request_id=p.candidate_id
 WHERE p.id=r.republication_id AND x.round_id=r.id AND p.state='published')
 FROM external_review_rounds r WHERE r.publication_id=$1 ORDER BY r.round LIMIT 4`, publicationID)
	if e != nil {
		return externalChain{}, ErrExternalReview
	}
	defer rows.Close()
	chain := externalChain{head: publishedHead, tree: publishedTree, published: publishedHead}
	open := false
	n := 0
	for rows.Next() {
		var round int
		var state, digest, head, tree string
		var lineage []byte
		var republished bool
		if rows.Scan(&round, &state, &lineage, &digest, &head, &tree, &republished) != nil {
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
		if open || !republished || l.ParentHeadSHA != chain.head || !modelSHA.MatchString(head) || !modelSHA.MatchString(tree) || head == chain.head {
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
	t, e := db.ExternalReviewMergeTarget(ctx, publicationID, publishedHead, publishedTree)
	return t.Head, t.Tree, e
}

// ExternalReviewMergeTarget is the head a publication's merge must expect,
// its Git tree, and the head's recorded parent chain (mergegate.Expected.Lineage).
type ExternalReviewMergeTarget struct {
	Head, Tree, Lineage string
}

// ExternalReviewMergeTarget returns ExternalReviewMergeHead's head and tree
// with the recorded lineage behind that head, read in one walk: empty for the
// published head (its parent is the base), else the earlier pushed results,
// nearest first, and the published head. The merge gate accepts the head only
// with exactly that parentage (mergegate.Client.Collect).
func (db *DB) ExternalReviewMergeTarget(ctx context.Context, publicationID, publishedHead, publishedTree string) (ExternalReviewMergeTarget, error) {
	if !publicationIDPattern.MatchString(publicationID) || !modelSHA.MatchString(publishedHead) || !modelSHA.MatchString(publishedTree) {
		return ExternalReviewMergeTarget{}, ErrExternalReview
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "release-manager") != nil {
		return ExternalReviewMergeTarget{}, ErrExternalReview
	}
	chain, e := externalReviewChain(ctx, db.Pool, publicationID, publishedHead, publishedTree)
	if e != nil {
		return ExternalReviewMergeTarget{}, e
	}
	return ExternalReviewMergeTarget{Head: chain.head, Tree: chain.tree, Lineage: chain.lineage()}, nil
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

// ExternalRepublishRecovery is a republication whose fast-forward the
// journal shows applied (tree, commit and republish acknowledged, from the
// write's response or by reconciliation) but whose round was never recorded
// as pushed: FinishRepublication failed (a crash, an expired claim, the round
// deadline) or the uncertain republish was reconciled as applied. It is read
// only after the attempt settled.
type ExternalRepublishRecovery struct {
	RequestID, RoundID, Repository string
	Branch                         string
	PullRequest                    int
	// ParentHeadSHA, CommitSHA and TreeSHA are the head the commit
	// fast-forwarded, the journaled commit and its Git tree.
	ParentHeadSHA, CommitSHA, TreeSHA string
}

// recoverableRepublication selects the settled, failed republications whose
// three effects are acknowledged and whose round (handed off, not pushed,
// planned or past its deadline) is the publication's latest, with no merge
// request sent.
const recoverableRepublication = `SELECT q.id,r.id,q.repository,q.payload,q.plan_digest FROM publication_requests q
 JOIN external_repair_executions x ON x.child_request_id=q.candidate_id JOIN external_review_rounds r ON r.id=x.round_id
 WHERE q.state='failed' AND q.claim_until+` + publicationSettle + `<clock_timestamp()
 AND r.state IN ('planned','expired') AND r.handoff_id IS NOT NULL AND r.republication_id IS NULL
 AND NOT EXISTS(SELECT 1 FROM external_review_rounds later WHERE later.publication_id=r.publication_id AND later.round>r.round)
 AND NOT EXISTS(SELECT 1 FROM merge_requests m WHERE m.publication_id=r.publication_id AND m.reason NOT IN (` + mergeOpenReasons + `))
 AND (SELECT count(*) FROM publication_effects e WHERE e.request_id=q.id AND e.completed_at IS NOT NULL AND e.not_sent_at IS NULL AND e.kind IN ('tree','commit','republish'))=3`

// externalRepublishRecovery re-derives one recovery from the journal: the
// payload's round binding, the acknowledged effects (the republish receipt
// at the commit, on the original publication's pull request) and the chain
// (every earlier round pushed, ending at the commit's parent).
func externalRepublishRecovery(ctx context.Context, tx *sql.Tx, requestID, roundID, repository string, payload []byte) (ExternalRepublishRecovery, error) {
	bound, publicationID, parent, ok := republishBinding(payload)
	if !ok || bound != roundID {
		return ExternalRepublishRecovery{}, ErrExternalReview
	}
	effects, e := readPublicationEffects(ctx, tx, requestID)
	if e != nil || len(effects) != 3 {
		return ExternalRepublishRecovery{}, ErrExternalReview
	}
	for i, kind := range []string{"tree", "commit", "republish"} {
		if effects[i].Kind != kind {
			return ExternalRepublishRecovery{}, ErrExternalReview
		}
	}
	branch, number, _, ok := republishTarget(ctx, tx, payload)
	tree, commit, moved := effects[0].Receipt, effects[1].Receipt, effects[2].Receipt
	if !ok || commit.SHA != moved.SHA || moved.Branch != branch || moved.PullRequest != number || commit.SHA == parent {
		return ExternalRepublishRecovery{}, ErrExternalReview
	}
	var round int
	var lineage []byte
	var lineageDigest string
	if tx.QueryRowContext(ctx, `SELECT round,lineage,lineage_sha256 FROM external_review_rounds WHERE id=$1 AND publication_id=$2`, roundID, publicationID).Scan(&round, &lineage, &lineageDigest) != nil || authority.Digest(lineage) != lineageDigest {
		return ExternalRepublishRecovery{}, ErrExternalReview
	}
	var l struct {
		ParentHeadSHA string `json:"parentHeadSHA"`
	}
	if json.Unmarshal(lineage, &l) != nil || l.ParentHeadSHA != parent {
		return ExternalRepublishRecovery{}, ErrExternalReview
	}
	fact, e := readPublishedRecord(ctx, tx, publicationID)
	if e != nil {
		return ExternalRepublishRecovery{}, ErrExternalReview
	}
	var proof PublicationProof
	if authority.DecodeStrict(fact.Proof, &proof) != nil {
		return ExternalRepublishRecovery{}, ErrExternalReview
	}
	chain, e := externalReviewChain(ctx, tx, publicationID, proof.CommitSHA, "")
	if e != nil || len(chain.pushed) != round-1 || chain.head != parent {
		return ExternalRepublishRecovery{}, ErrExternalReview
	}
	return ExternalRepublishRecovery{RequestID: requestID, RoundID: roundID, Repository: repository, Branch: branch, PullRequest: number,
		ParentHeadSHA: parent, CommitSHA: commit.SHA, TreeSHA: tree.SHA}, nil
}

// ExternalRepublishRecoveries lists up to limit republications to recover,
// oldest first. It grants nothing: RecoverRepublication still requires a
// fresh branch read at the commit.
func (db *DB) ExternalRepublishRecoveries(ctx context.Context, limit int) ([]ExternalRepublishRecovery, error) {
	if limit < 1 || limit > 16 {
		return nil, ErrExternalReview
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var result []ExternalRepublishRecovery
	e := db.WithTx(ctx, func(tx *sql.Tx) error {
		if AssertComponent(ctx, tx, "release-manager") != nil {
			return ErrExternalReview
		}
		type row struct {
			id, round, repository, plan string
			payload                     []byte
		}
		var rows []row
		list, e := tx.QueryContext(ctx, recoverableRepublication+` ORDER BY q.created_at,q.id LIMIT $1`, limit)
		if e != nil {
			return ErrExternalReview
		}
		for list.Next() {
			var v row
			if list.Scan(&v.id, &v.round, &v.repository, &v.payload, &v.plan) != nil {
				list.Close()
				return ErrExternalReview
			}
			rows = append(rows, v)
		}
		if list.Close() != nil || list.Err() != nil {
			return ErrExternalReview
		}
		for _, v := range rows {
			// A row the journal does not re-derive is skipped, not an error,
			// so it never hides the others.
			if r, e := externalRepublishRecovery(ctx, tx, v.id, v.round, v.repository, v.payload); e == nil {
				result = append(result, r)
			}
		}
		return nil
	})
	if e != nil {
		return nil, ErrExternalReview
	}
	return result, nil
}

// RecoverRepublication records a recovered republication: the round as
// pushed (even past its deadline) with the journaled commit, its tree and
// the republication, and the request as published with a proof of its
// effects. observed must be a read-only observation of the branch exactly at
// the commit (an observed republish receipt). It re-checks everything under
// the publication claim lock, so no claim runs meanwhile.
func (db *DB) RecoverRepublication(ctx context.Context, r ExternalRepublishRecovery, observed PublicationReceipt) error {
	if !publicationIDPattern.MatchString(r.RequestID) || !externalRoundID.MatchString(r.RoundID) || !observed.Observed || observed.Kind != "republish" || !validPublicationReceipt(observed) ||
		observed.SHA != r.CommitSHA || observed.Branch != r.Branch || observed.PullRequest != r.PullRequest {
		return ErrExternalReview
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return db.WithTx(ctx, func(tx *sql.Tx) error {
		if AssertComponent(ctx, tx, "release-manager") != nil {
			return ErrExternalReview
		}
		// The same lock ClaimPublication takes: no claim can start meanwhile.
		if _, e := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(73421025)`); e != nil {
			return ErrExternalReview
		}
		var id, round, repository, planDigest string
		var payload []byte
		if tx.QueryRowContext(ctx, recoverableRepublication+` AND q.id=$1 AND r.id=$2 FOR UPDATE OF q,r`, r.RequestID, r.RoundID).Scan(&id, &round, &repository, &payload, &planDigest) != nil {
			return ErrExternalReview
		}
		current, e := externalRepublishRecovery(ctx, tx, id, round, repository, payload)
		if e != nil || current != r {
			return ErrExternalReview
		}
		effects, e := readPublicationEffects(ctx, tx, id)
		if e != nil {
			return ErrExternalReview
		}
		raw, _ := json.Marshal(effects)
		proof, _ := json.Marshal(PublicationProof{Version: "ai-sdlc.publication-proof/v1", PublicationID: id, PlanSHA256: planDigest, EffectsSHA256: authority.Digest(raw),
			CommitSHA: r.CommitSHA, Branch: r.Branch, PullRequest: r.PullRequest})
		result, e := tx.ExecContext(ctx, `UPDATE external_review_rounds SET state='pushed',result_head=$2,result_tree=$3,republication_id=$4,finished_at=COALESCE(finished_at,clock_timestamp())
 WHERE id=$1 AND state IN ('planned','expired') AND handoff_id IS NOT NULL AND republication_id IS NULL`, round, r.CommitSHA, r.TreeSHA, id)
		if e != nil {
			return ErrExternalReview
		}
		if n, e := result.RowsAffected(); e != nil || n != 1 {
			return ErrExternalReview
		}
		result, e = tx.ExecContext(ctx, `UPDATE publication_requests SET state='published',reason='',proof=$2 WHERE id=$1 AND state='failed'`, id, proof)
		if e != nil {
			return ErrExternalReview
		}
		if n, e := result.RowsAffected(); e != nil || n != 1 {
			return ErrExternalReview
		}
		return nil
	})
}

// ExpireDeadRepublications fails, as expired, every queued republication
// whose round is no longer live: not planned, past its deadline, or with a
// merge request of its publication sent. Such a request can never be claimed
// (ReadExternalRepublishTarget refuses it), and NextPublication returns the
// oldest queued request, so left queued it would block every later
// publication until its own expiry. Only an installation that enables
// external review repair calls it.
func (db *DB) ExpireDeadRepublications(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "release-manager") != nil {
		return ErrExternalReview
	}
	if _, e := db.Pool.ExecContext(ctx, `UPDATE publication_requests q SET state='failed',reason='expired' WHERE q.state='queued' AND EXISTS(
 SELECT 1 FROM external_repair_executions x JOIN external_review_rounds r ON r.id=x.round_id
 WHERE x.child_request_id=q.candidate_id AND (r.state<>'planned' OR r.deadline_at<=clock_timestamp()
 OR EXISTS(SELECT 1 FROM merge_requests m WHERE m.publication_id=r.publication_id AND m.reason NOT IN (`+mergeOpenReasons+`))))`); e != nil {
		return ErrExternalReview
	}
	return nil
}

// ExternalRoundReview is the evidence a pushed round's per-item replies rest
// on: the signed publication command of the round's republication (its
// payload), and the passed independent review proof of the round's child
// candidate that the command names.
type ExternalRoundReview struct {
	ChildCandidateID string
	Publication      []byte
	Proof            []byte
}

// ExternalReviewRoundReview reads the evidence of a pushed round whose
// republication published: the publication command and the passed review
// of the round's own child candidate. The caller checks the bindings
// (externalreview.ItemReview and the command's review digest).
func (db *DB) ExternalReviewRoundReview(ctx context.Context, roundID string) (ExternalRoundReview, error) {
	if !externalRoundID.MatchString(roundID) {
		return ExternalRoundReview{}, ErrExternalReview
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "release-manager") != nil {
		return ExternalRoundReview{}, ErrExternalReview
	}
	var r ExternalRoundReview
	if db.Pool.QueryRowContext(ctx, `SELECT x.child_request_id,q.payload,v.proof FROM external_review_rounds r
 JOIN external_repair_executions x ON x.round_id=r.id JOIN publication_requests q ON q.id=r.republication_id AND q.candidate_id=x.child_request_id
 JOIN review_runs v ON v.id=q.review_id AND v.candidate_id=x.child_request_id
 WHERE r.id=$1 AND r.state='pushed' AND q.state='published' AND v.state='passed'`, roundID).Scan(&r.ChildCandidateID, &r.Publication, &r.Proof) != nil ||
		len(r.Publication) < 2 || len(r.Publication) > 16384 || len(r.Proof) < 2 || len(r.Proof) > 65536 {
		return ExternalRoundReview{}, ErrExternalReview
	}
	return r, nil
}
