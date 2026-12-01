package publicationflow

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/publication"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/publicationrecovery"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/sourcefetch"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/verificationflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
	"strings"
	"time"
)

// Transport is trusted implementation code. Installed runtimes must construct
// publication.Writer from their fixed credential; no issue supplies a transport.
type Transport interface {
	CreateTree(context.Context, publication.WriteFence, publication.TreePlan) (string, error)
	CreateCommit(context.Context, publication.WriteFence, publication.TreePlan, string, time.Time) (string, error)
	CreateBranch(context.Context, publication.WriteFence, publication.TreePlan, string) error
	CreatePullRequest(context.Context, publication.WriteFence, publication.TreePlan, string, string, string) (publication.PublishedPullRequest, error)
}
type Proof = store.PublicationProof

// ControllerError names the stage that stopped a publication. Class is the
// bounded writer class (publication.StopClass) when the stage is a forge
// write, and for the "authority" stage before the claim it says which check
// refused: "current-<step>" (the first proof), "revision" (the authorizing
// revision after the source fetch), "recheck-<step>" (the proof re-read
// before the claim) or "changed" (the re-read proof differs), where <step>
// is one of ProofSteps.
type ControllerError struct{ Stage, Class string }

func (e ControllerError) Error() string {
	if e.Stage == "authority" && knownAuthorityClass(e.Class) {
		return "publication stopped at authority-" + e.Class
	}
	return "publication stopped at " + e.Stage
}

func knownAuthorityClass(class string) bool {
	if class == "revision" || class == "changed" {
		return true
	}
	for _, prefix := range []string{"current-", "recheck-"} {
		if strings.HasPrefix(class, prefix) {
			for _, s := range ProofSteps {
				if class == prefix+s {
					return true
				}
			}
		}
	}
	return false
}

// DiagnosticStage is bounded controller metadata for the stop log, for example
// "tree-status-422" or "commit-transport". It never carries a response body,
// URL, credential or candidate text.
func DiagnosticStage(err error) string {
	var stopped ControllerError
	if !errors.As(err, &stopped) {
		return "unknown"
	}
	switch stopped.Stage {
	case "authority":
		if knownAuthorityClass(stopped.Class) {
			return "authority-" + stopped.Class
		}
		return stopped.Stage
	case "configuration", "source", "tree-plan", "claim", "proof", "commit-proof", "round", "scope", "republish":
		return stopped.Stage
	case "tree", "commit", "branch", "pull-request":
		if knownClass(stopped.Class) {
			return stopped.Stage + "-" + stopped.Class
		}
		return stopped.Stage
	}
	return "unknown"
}

func knownClass(class string) bool {
	switch class {
	case publication.StopTransport, publication.StopResponse, publication.StopMismatch, publication.StopFence, "status-invalid":
		return true
	}
	if len(class) == len("status-000") && strings.HasPrefix(class, "status-") {
		for _, c := range class[len("status-"):] {
			if (c < '0' || c > '9') && c != 'x' {
				return false
			}
		}
		return true
	}
	return false
}

type SourceLoader func(context.Context, string, string) (workspacebundle.Bundle, error)

func fetchSource(ctx context.Context, repo, sha string) (workspacebundle.Bundle, error) {
	client, e := sourcefetch.New(repo, "")
	if e != nil {
		return workspacebundle.Bundle{}, e
	}
	return client.Fetch(ctx, sha)
}

// Run takes only an identifier from the signed durable queue. No branch, patch,
// model answer, target URL or permission can be supplied by an external caller.
func Run(ctx context.Context, db *store.DB, policy verificationflow.PolicyLoader, review ReviewLoader, id string, writer Transport) (Proof, error) {
	return run(ctx, db, policy, review, id, writer, nil, fetchSource)
}

// RunRepublishing is Run with a republisher, which an external review repair
// candidate requires (its command carries ExternalReview). Without one such a
// candidate stops at "configuration"; no other candidate uses it.
func RunRepublishing(ctx context.Context, db *store.DB, policy verificationflow.PolicyLoader, review ReviewLoader, id string, writer Transport, republisher Republisher) (Proof, error) {
	return run(ctx, db, policy, review, id, writer, republisher, fetchSource)
}

func run(ctx context.Context, db *store.DB, policy verificationflow.PolicyLoader, review ReviewLoader, id string, writer Transport, republisher Republisher, fetch SourceLoader) (proof Proof, err error) {
	if db == nil || policy == nil || review == nil || writer == nil || fetch == nil {
		return proof, ControllerError{Stage: "configuration"}
	}
	ctx, cancel := context.WithTimeout(ctx, 160*time.Second)
	defer cancel()
	c, record, e := CurrentProof(ctx, db, policy, review, id)
	if e != nil {
		return proof, ControllerError{Stage: "authority", Class: "current-" + proofStep(e)}
	}
	// An external review repair candidate fast-forwards its round's pull
	// request branch; the round, the original publication and the chain
	// head are re-read before the plan and before every effect.
	var target *store.ExternalRepublishTarget
	if c.ExternalReview != nil {
		if republisher == nil {
			return proof, ControllerError{Stage: "configuration"}
		}
		t, e := republishAuthority(ctx, db, policy, review, c)
		if e != nil {
			return proof, ControllerError{Stage: "round"}
		}
		target = &t
	}
	prepareCtx, stop := context.WithTimeout(ctx, 40*time.Second)
	source, e := fetch(prepareCtx, c.Repository, c.SourceSHA)
	stop()
	if e != nil {
		return proof, ControllerError{Stage: "source"}
	}
	// The plan's manifest (scope and commit identity) must be the one bound by
	// the policy that authorized the command, not whatever manifest the
	// process holds after a concurrent reload.
	authorizing, _, _, e := policy()
	if e != nil || authorizing.Revision() != c.AuthorityRevision {
		return proof, ControllerError{Stage: "authority", Class: "revision"}
	}
	plan, e := publication.PrepareTree(c, authorizing.ProjectSHA256, source, record.Delta)
	if e != nil {
		return proof, ControllerError{Stage: "tree-plan"}
	}
	if target != nil {
		// Code, not the prompt, decides which files the repair may change
		// relative to the commit it fast-forwards from.
		if republishScope(ctx, db, authorizing.ProjectSHA256, c, record) != nil {
			return proof, ControllerError{Stage: "scope"}
		}
	}
	planDigest := publication.PlanDigest(c, plan)
	var raw []byte
	current, _, e := CurrentProof(ctx, db, policy, review, id)
	if e != nil {
		return proof, ControllerError{Stage: "authority", Class: "recheck-" + proofStep(e)}
	}
	if current.ID() != c.ID() {
		return proof, ControllerError{Stage: "authority", Class: "changed"}
	}
	claim, e := db.ClaimPublication(ctx, id, planDigest)
	if e != nil {
		return proof, ControllerError{Stage: "claim"}
	}
	ctx, stopClaim := context.WithDeadline(ctx, claim.Until)
	defer stopClaim()
	stage := "authority"
	defer func() {
		if recover() != nil {
			err = ControllerError{Stage: stage}
		}
		if err != nil {
			proof = Proof{}
			cleanup, stop := context.WithTimeout(context.Background(), 3*time.Second)
			defer stop()
			_ = db.StopPublication(cleanup, claim, "uncertain")
		}
	}()
	fence := func(ctx context.Context) error {
		current, _, e := CurrentProof(ctx, db, policy, review, id)
		if e != nil || current.ID() != c.ID() {
			return publication.ErrPublication
		}
		if target != nil {
			// The round is still live, unmerged and at the same chain head.
			if roundUnchanged(ctx, func(ctx context.Context) (store.ExternalRepublishTarget, error) {
				return republishAuthority(ctx, db, policy, review, c)
			}, *target) != nil {
				return publication.ErrPublication
			}
		}
		return db.CheckPublication(ctx, claim)
	}
	// class is the bounded writer class of the last forge write that failed.
	class := ""
	effect := func(kind string, invoke func(publication.WriteFence) (store.PublicationReceipt, error)) error {
		var intent store.PublicationEffect
		calls := 0
		transportFence := func(ctx context.Context, digest string) error {
			if !workspacebundle.ValidDigest(digest) {
				return publication.ErrPublication
			}
			calls++
			if calls == 1 {
				if fence(ctx) != nil {
					return publication.ErrPublication
				}
				var e error
				intent, e = db.BeginPublicationEffect(ctx, claim, kind, digest)
				if e != nil {
					return e
				}
				if fence(ctx) != nil {
					cleanup, stop := context.WithTimeout(context.Background(), 3*time.Second)
					defer stop()
					// Still in the writer's pre-send callback: transport has not started.
					_ = db.SealPublicationNotSent(cleanup, intent)
					return publication.ErrPublication
				}
				return nil
			}
			if calls != 2 || intent.RequestDigest != digest {
				return publication.ErrPublication
			}
			return fence(ctx)
		}
		receipt, e := invoke(transportFence)
		if republishNotSent(e, calls, intent.Token != "") {
			// The republisher returned before its pre-send fence passed (the
			// branch had already moved, or the fence refused call 2): no write
			// was sent, so the intent is sealed and nothing is quarantined.
			cleanup, stop := context.WithTimeout(context.Background(), 3*time.Second)
			defer stop()
			_ = db.SealPublicationNotSent(cleanup, intent)
			return publication.ErrPublication
		}
		if e != nil || calls != 2 || intent.Token == "" || receipt.Kind != kind {
			return publication.ErrPublication
		}
		if fence(ctx) != nil || db.AcknowledgePublicationEffect(ctx, intent, receipt) != nil {
			return publication.ErrPublication
		}
		return fence(ctx)
	}
	stage = "tree"
	if effect("tree", func(f publication.WriteFence) (store.PublicationReceipt, error) {
		sha, e := writer.CreateTree(ctx, f, plan)
		class = publication.StopClass(e)
		if e != nil || sha != plan.ExpectedTreeSHA {
			return store.PublicationReceipt{}, publication.ErrPublication
		}
		return store.PublicationReceipt{Version: "ai-sdlc.publication-receipt/v1", Kind: "tree", SHA: sha}, nil
	}) != nil {
		return proof, ControllerError{Stage: stage, Class: class}
	}
	stage = "commit"
	commit := ""
	if effect("commit", func(f publication.WriteFence) (store.PublicationReceipt, error) {
		var e error
		// A republished commit's only parent is the head it fast-forwards
		// (republishAuthority checked that the target's is the command's).
		commit, e = writer.CreateCommit(ctx, f, plan, publication.CommitParent(c), claim.CommitTime)
		class = publication.StopClass(e)
		if e != nil || !workspacebundle.ValidSourceSHA(commit) {
			return store.PublicationReceipt{}, publication.ErrPublication
		}
		return store.PublicationReceipt{Version: "ai-sdlc.publication-receipt/v1", Kind: "commit", SHA: commit}, nil
	}) != nil {
		return proof, ControllerError{Stage: stage, Class: class}
	}
	if target != nil {
		stage = "republish"
		if effect("republish", func(f publication.WriteFence) (store.PublicationReceipt, error) {
			e := republisher.FastForward(ctx, f, target.Branch, target.ParentHeadSHA, commit)
			if e != nil {
				return store.PublicationReceipt{}, e
			}
			return store.PublicationReceipt{Version: "ai-sdlc.publication-receipt/v1", Kind: "republish", SHA: commit, Branch: target.Branch, PullRequest: target.PullRequest}, nil
		}) != nil {
			return proof, ControllerError{Stage: stage}
		}
		stage = "proof"
		evidence, e := db.ReadPublicationEffects(ctx, claim)
		if e != nil || fence(ctx) != nil {
			return proof, ControllerError{Stage: stage}
		}
		raw, _ = json.Marshal(evidence)
		proof = Proof{Version: "ai-sdlc.publication-proof/v1", PublicationID: id, PlanSHA256: planDigest, EffectsSHA256: authority.Digest(raw), CommitSHA: commit, Branch: target.Branch, PullRequest: target.PullRequest}
		raw, _ = json.Marshal(proof)
		if db.FinishRepublication(ctx, claim, raw, c.ExternalReview.RoundID) != nil {
			return Proof{}, ControllerError{Stage: "commit-proof"}
		}
		return proof, nil
	}
	stage = "branch"
	if effect("branch", func(f publication.WriteFence) (store.PublicationReceipt, error) {
		e := writer.CreateBranch(ctx, f, plan, commit)
		class = publication.StopClass(e)
		if e != nil {
			return store.PublicationReceipt{}, e
		}
		return store.PublicationReceipt{Version: "ai-sdlc.publication-receipt/v1", Kind: "branch", SHA: commit, Branch: plan.Branch}, nil
	}) != nil {
		return proof, ControllerError{Stage: stage, Class: class}
	}
	stage = "pull-request"
	number := 0
	if effect("pull-request", func(f publication.WriteFence) (store.PublicationReceipt, error) {
		pr, e := writer.CreatePullRequest(ctx, f, plan, c.SourceSHA, commit, planDigest)
		class = publication.StopClass(e)
		if e != nil || pr.HeadSHA != commit || pr.Branch != plan.Branch || pr.Number < 1 {
			return store.PublicationReceipt{}, publication.ErrPublication
		}
		number = pr.Number
		return store.PublicationReceipt{Version: "ai-sdlc.publication-receipt/v1", Kind: "pull-request", SHA: commit, Branch: plan.Branch, PullRequest: number}, nil
	}) != nil {
		return proof, ControllerError{Stage: stage, Class: class}
	}
	stage = "proof"
	evidence, e := db.ReadPublicationEffects(ctx, claim)
	if e != nil || fence(ctx) != nil {
		return proof, ControllerError{Stage: stage}
	}
	raw, _ = json.Marshal(evidence)
	proof = Proof{Version: "ai-sdlc.publication-proof/v1", PublicationID: id, PlanSHA256: planDigest, EffectsSHA256: authority.Digest(raw), CommitSHA: commit, Branch: plan.Branch, PullRequest: number}
	raw, _ = json.Marshal(proof)
	if db.FinishPublication(ctx, claim, raw) != nil {
		return Proof{}, ControllerError{Stage: "commit-proof"}
	}
	return proof, nil
}

// republishNotSent reports whether a failed effect is known never to have
// been sent: the journal recorded its intent (fence call 1) and the
// republisher reports ErrRepublishNotSent, which it returns only when its
// pre-send fence (call 2) was not reached or refused. Any other failure
// after call 1 stays uncertain for reconciliation.
func republishNotSent(e error, calls int, intent bool) bool {
	return e != nil && intent && (calls == 1 || calls == 2) && errors.Is(e, ErrRepublishNotSent)
}

type Runtime struct {
	DB     *store.DB
	Policy verificationflow.PolicyLoader
	Review ReviewLoader
	Writer Transport
	// Republisher fast-forwards a pull request branch for an external review
	// repair candidate. Nil refuses such candidates ("configuration").
	Republisher Republisher
	// ExternalReview is set when the installation enables external review
	// repair (and so grants its journal): each poll then expires queued
	// republications of rounds that are no longer live and recovers pushes
	// whose round was never recorded as pushed.
	ExternalReview bool
	// Reconciler and Observer, when both set, resolve an uncertain effect
	// that quarantines publication by a read-only forge observation.
	Reconciler *publicationrecovery.Reconciler
	Observer   publicationrecovery.Observer
	// Fetch reads the pinned source the plan is rebuilt from. Nil uses the
	// public source fetch; a test supplies a fixed snapshot instead.
	Fetch SourceLoader
}

func (r Runtime) PollOnce(ctx context.Context) (string, error) {
	if r.DB == nil || r.Policy == nil || r.Review == nil || r.Writer == nil {
		return "", ControllerError{Stage: "configuration"}
	}
	if e := r.DB.ExpirePublications(ctx); e != nil {
		return "", e
	}
	if r.ExternalReview {
		// A queued republication whose round is no longer live can never be
		// claimed: it is expired at once instead of blocking the queue.
		if e := r.DB.ExpireDeadRepublications(ctx); e != nil {
			return "", e
		}
		if r.Reconciler != nil && r.Observer != nil {
			// A republication whose push landed but whose round was never
			// recorded as pushed is finished from a fresh branch read. Its
			// failure never stops the poll: it is paced and retried.
			_, _, _ = r.Reconciler.RecoverRepublications(ctx, r.Observer)
		}
	}
	blocked, e := r.DB.PublicationBlocked(ctx)
	if e != nil {
		return "", e
	}
	if blocked {
		if r.Reconciler == nil || r.Observer == nil {
			return "publication-quarantined", nil
		}
		// The failed request stays failed: reconciliation only records what the
		// forge shows. The quarantine lifts once no uncertain effect remains;
		// the next poll then selects queued work as usual.
		if _, _, e = r.Reconciler.Step(ctx, r.Observer); e != nil {
			return "publication-quarantined", e
		}
		if blocked, e = r.DB.PublicationBlocked(ctx); e != nil || blocked {
			return "publication-quarantined", e
		}
		return "publication-reconciled", nil
	}
	id, e := r.DB.NextPublication(ctx)
	if e != nil || id == "" {
		return "publication-idle", e
	}
	fetch := r.Fetch
	if fetch == nil {
		fetch = fetchSource
	}
	if _, e = run(ctx, r.DB, r.Policy, r.Review, id, r.Writer, r.Republisher, fetch); e != nil {
		return "publication-stopped", e
	}
	return "pull-request-published", nil
}
