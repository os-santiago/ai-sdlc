// Package publicationrecovery resolves an uncertain publication effect by a
// read-only observation of the forge. It never writes to the forge, never
// resumes or retries the original publication, and never weakens the journal:
// an effect changes only to a receipt (it exists exactly as planned, or for a
// pull request, as planned on a base that has since moved) or to a
// known no-send (the forge proves it absent, which a missing branch cannot;
// for a republish, the branch is read away from the repaired commit, so the
// conditional update is not applied). Every other observation keeps the
// publication quarantined.
package publicationrecovery

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/platform/metrics"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/publication"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/sourcefetch"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// Observer is a read-only forge view; publication.Reader implements it.
type Observer interface {
	Observe(context.Context, publication.Expectation) (publication.Observation, error)
}

// SourceLoader reads the publication's immutable source snapshot.
type SourceLoader func(context.Context, string, string) (workspacebundle.Bundle, error)

// Outcomes are the closed set of named results of one reconciliation step.
const (
	// Completed: the effect exists exactly as planned; its receipt is recorded.
	Completed = "completed"
	// NotSent: the forge proves the effect absent; a known no-send is recorded.
	NotSent = "not-sent"
	// Mismatch: something exists that is not the planned effect. Quarantined.
	Mismatch = "mismatch"
	// Unavailable: the forge, source or journal could not be read or written. Quarantined.
	Unavailable = "unavailable"
	// Unplanned: the journaled facts do not re-derive the journaled request. Quarantined.
	Unplanned = "unplanned"
	// Unproven: the planned branch is absent, but a ref can be created and
	// deleted, so its absence does not prove the request was not applied.
	// Quarantined.
	Unproven = "unproven"
	// BaseMoved: the planned pull request exists on a base that moved after
	// the source was read (publication.ObservedBaseMoved, issue #1265). The
	// effect is known: its receipt is recorded as for Completed, so it never
	// quarantines. The request stays failed and is never merged.
	BaseMoved = "base-moved"
)

// Step reports one reconciliation attempt. It carries no body, token or URL.
type Step struct{ Kind, Outcome string }

var ErrRecovery = errors.New("publication reconciliation unavailable")

const (
	firstRetry = 30 * time.Second
	maxRetry   = 15 * time.Minute
	stepBudget = 60 * time.Second
)

// Reconciler holds only in-memory pacing: a quarantined effect is observed
// again after an exponential backoff (30 s doubling to 15 min), so a degraded
// forge sees a bounded read rate. Pacing grants nothing; a restart only
// observes sooner.
type Reconciler struct {
	DB *store.DB
	// Fetch reads the pinned source to rebuild a tree plan (default: the
	// public source fetch the controller uses).
	Fetch SourceLoader
	// Policy loads the installed authority policy. The default plan rebuild
	// uses the manifest that policy binds (its ProjectSHA256), which must
	// still be installed; without a policy the rebuild is unavailable. Only
	// the plan-determining inputs are bound, never the whole policy
	// revision: see prepare.
	Policy func() (authority.Policy, error)
	// Plan, when set, replaces the default plan rebuild (candidate delta
	// applied to the fetched source). Whatever it returns must still match the
	// claim's journaled plan digest and the effect's request digest.
	Plan func(context.Context, publication.Command) (publication.TreePlan, error)
	Now  func() time.Time
	Log  func(string, ...any)

	mu       sync.Mutex
	failures map[string]int
	next     map[string]time.Time
}

func (r *Reconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func fetchSource(ctx context.Context, repo, sha string) (workspacebundle.Bundle, error) {
	client, e := sourcefetch.New(repo, "")
	if e != nil {
		return workspacebundle.Bundle{}, e
	}
	return client.Fetch(ctx, sha)
}

var errUnavailable = errors.New("publication plan evidence unavailable")

// prepare rebuilds the plan exactly as the controller did: the immutable
// candidate delta applied to the pinned source, under the manifest (scope and
// commit identity) that the installed policy binds. A read failure is
// unavailability; a plan the evidence cannot rebuild is ErrPublication.
//
// It binds only what determines the plan, not the whole policy revision:
// the controller already proved authority when it claimed, and this
// rebuild authorizes nothing (it only names what to observe). So an
// unrelated later policy edit, such as a freeze set during an incident,
// does not leave a tree or commit effect permanently unplanned. A manifest
// change that alters any planned byte is refused: the policy must name the command's
// repository and bind a manifest that is installed (project.Bound),
// PrepareTree re-applies that manifest's scope, and the caller requires
// the rebuilt plan to reproduce the plan digest the claim journaled, which
// binds the whole plan (the tree, branch, message and commit identity).
// A manifest that would plan any different byte, or no longer permits
// the write, therefore yields Unplanned.
func (r *Reconciler) prepare(ctx context.Context, cmd publication.Command) (publication.TreePlan, error) {
	if r.Policy == nil {
		return publication.TreePlan{}, errUnavailable
	}
	installed, e := r.Policy()
	if e != nil {
		return publication.TreePlan{}, errUnavailable
	}
	if installed.Repository != cmd.Repository {
		return publication.TreePlan{}, publication.ErrPublication
	}
	if _, ok := project.Bound(cmd.Repository, installed.ProjectSHA256); !ok {
		return publication.TreePlan{}, publication.ErrPublication
	}
	candidate, e := r.DB.ReadPublicationCandidate(ctx, cmd.CandidateID)
	if e != nil {
		return publication.TreePlan{}, errUnavailable
	}
	fetch := r.Fetch
	if fetch == nil {
		fetch = fetchSource
	}
	read, stop := context.WithTimeout(ctx, 40*time.Second)
	source, e := fetch(read, cmd.Repository, cmd.SourceSHA)
	stop()
	if e != nil {
		return publication.TreePlan{}, errUnavailable
	}
	plan, e := publication.PrepareTree(cmd, installed.ProjectSHA256, source, candidate.Delta)
	if e != nil {
		return publication.TreePlan{}, publication.ErrPublication
	}
	return plan, nil
}

// Step reconciles at most one settled uncertain effect that is not pacing.
// It reports false when nothing was attempted.
func (r *Reconciler) Step(ctx context.Context, observer Observer) (Step, bool, error) {
	if r == nil || r.DB == nil || observer == nil {
		return Step{}, false, ErrRecovery
	}
	candidates, e := r.DB.PublicationReconciliations(ctx, 16)
	if e != nil {
		return Step{}, false, ErrRecovery
	}
	r.mu.Lock()
	if r.failures == nil {
		r.failures, r.next = map[string]int{}, map[string]time.Time{}
	}
	if len(candidates) < 16 {
		// Forget pacing for effects resolved elsewhere.
		listed := map[string]bool{}
		for _, c := range candidates {
			listed[c.EffectToken] = true
		}
		for token := range r.next {
			if !listed[token] {
				delete(r.next, token)
				delete(r.failures, token)
			}
		}
	}
	now := r.now()
	var selected *store.PublicationReconciliation
	for i := range candidates {
		if !now.Before(r.next[candidates[i].EffectToken]) {
			selected = &candidates[i]
			break
		}
	}
	r.mu.Unlock()
	if selected == nil {
		return Step{}, false, nil
	}
	step := Step{selected.Kind, r.reconcile(ctx, observer, *selected)}
	r.mu.Lock()
	if step.Outcome == Completed || step.Outcome == NotSent || step.Outcome == BaseMoved {
		delete(r.failures, selected.EffectToken)
		delete(r.next, selected.EffectToken)
	} else {
		r.failures[selected.EffectToken]++
		wait := maxRetry
		if n := r.failures[selected.EffectToken]; n < 6 {
			wait = min(firstRetry<<(n-1), maxRetry)
		}
		r.next[selected.EffectToken] = r.now().Add(wait)
	}
	r.mu.Unlock()
	logf := r.Log
	if logf == nil {
		logf = log.Printf
	}
	// Bounded line: a journal kind and a closed outcome, nothing from the forge.
	logf("publication reconciliation: effect=%s outcome=%s", step.Kind, step.Outcome)
	metrics.Reconciliation(step.Kind, step.Outcome)
	return step, true, nil
}

func (r *Reconciler) reconcile(ctx context.Context, observer Observer, c store.PublicationReconciliation) string {
	if !c.Consistent {
		// Its predecessors are not exactly the acknowledged effects: nothing
		// can be planned, so it stays quarantined, paced like any other.
		return Unplanned
	}
	ctx, cancel := context.WithTimeout(ctx, stepBudget)
	defer cancel()
	x, outcome := r.expect(ctx, c)
	if outcome != "" {
		return outcome
	}
	seen, e := observer.Observe(ctx, x)
	if e != nil {
		return Unavailable
	}
	switch outcome := Classify(c.Kind, seen.State); outcome {
	case Completed, BaseMoved:
		receipt := store.PublicationReceipt{Version: "ai-sdlc.publication-receipt/v1", Kind: c.Kind, SHA: x.SHA, Observed: true}
		if c.Kind == publication.EffectBranch || c.Kind == publication.EffectPullRequest || c.Kind == publication.EffectRepublish {
			receipt.Branch = x.Branch
		}
		if c.Kind == publication.EffectRepublish {
			var cmd publication.Command
			if authority.DecodeStrict(c.Payload, &cmd) != nil || cmd.ExternalReview == nil {
				return Unplanned
			}
			_, number, err := r.target(ctx, cmd.ExternalReview.PublicationID)
			if err != nil {
				return Unavailable
			}
			receipt.PullRequest = number
		}
		if c.Kind == publication.EffectPullRequest {
			if seen.PullRequest < 1 {
				return Mismatch
			}
			receipt.PullRequest = seen.PullRequest
		}
		if r.DB.ResolvePublicationEffect(ctx, c, &receipt) != nil {
			return Unavailable
		}
		return outcome
	case NotSent:
		if r.DB.ResolvePublicationEffect(ctx, c, nil) != nil {
			return Unavailable
		}
		return NotSent
	case Unproven, Mismatch:
		return outcome
	}
	return Unavailable
}

// Classify maps one settled observation of an effect to its outcome:
//   - exact: Completed (the receipt is recorded);
//   - absent: NotSent, because only an object that cannot be deleted once
//     written proves a no-send by its absence (a content-addressed tree or
//     commit that nothing yet references, or a pull request, whose reader
//     checks its head branch). A branch may have been created and then
//     deleted by someone else: Unproven. A republish read at its parent was
//     not applied, and nothing still in flight can apply it: NotSent;
//   - different: Mismatch, except for a republish: the update applies only
//     from the parent (beforeOid), so a branch at a third commit (or gone)
//     does not hold the repaired commit and can no longer take it. It is
//     not applied (NotSent): the round stays unpushed, and the merge and
//     replies keep expecting the chain head, which the branch no longer is.
//     Quarantining every publication on it would never end;
//   - base-moved (a pull request only): BaseMoved. The planned pull request
//     exists, on a base that moved after the source was read; its receipt
//     is recorded as for exact. For any other kind it is Unavailable.
//
// Any other state is Unavailable.
func Classify(kind, state string) string {
	switch state {
	case publication.ObservedExact:
		return Completed
	case publication.ObservedBaseMoved:
		if kind == publication.EffectPullRequest {
			return BaseMoved
		}
		return Unavailable
	case publication.ObservedAbsent:
		if kind == publication.EffectBranch {
			return Unproven
		}
		return NotSent
	case publication.ObservedDifferent:
		if kind == publication.EffectRepublish {
			return NotSent
		}
		return Mismatch
	}
	return Unavailable
}

// expect re-derives the exact write the journal recorded: the signed command,
// the claim's plan digest and commit time, and acknowledged predecessors. The
// derived request digest must equal the one journaled before the POST.
func (r *Reconciler) expect(ctx context.Context, c store.PublicationReconciliation) (publication.Expectation, string) {
	var cmd publication.Command
	if authority.Digest(c.Payload) != c.PayloadDigest || authority.DecodeStrict(c.Payload, &cmd) != nil || cmd.ID() != c.RequestID || cmd.Repository != c.Repository {
		return publication.Expectation{}, Unplanned
	}
	receipt := func(i int) store.PublicationReceipt {
		if i < len(c.Completed) {
			return c.Completed[i].Receipt
		}
		return store.PublicationReceipt{}
	}
	var x publication.Expectation
	var e error
	// rebuild returns the plan the claim journaled, or an outcome. The plan
	// carries the tree and the recorded commit identity.
	rebuild := func() (publication.TreePlan, string) {
		plan := r.Plan
		if plan == nil {
			plan = r.prepare
		}
		p, err := plan(ctx, cmd)
		if errors.Is(err, publication.ErrPublication) {
			return p, Unplanned
		}
		if err != nil {
			return p, Unavailable
		}
		// The claim journaled this digest of the command and its whole plan.
		if publication.PlanDigest(cmd, p) != c.PlanDigest {
			return p, Unplanned
		}
		return p, ""
	}
	switch c.Kind {
	case publication.EffectTree:
		p, outcome := rebuild()
		if outcome != "" {
			return x, outcome
		}
		x, e = publication.ExpectTree(p, cmd.SourceSHA)
	case publication.EffectCommit:
		p, outcome := rebuild()
		if outcome != "" {
			return x, outcome
		}
		// The commit is made on the acknowledged tree, with the plan's identity.
		if receipt(0).SHA != p.ExpectedTreeSHA {
			return x, Unplanned
		}
		// A republished commit's only parent is the head it fast-forwarded.
		x, e = publication.ExpectCommit(p, publication.CommitParent(cmd), c.CommitTime)
	case publication.EffectRepublish:
		// The original publication's branch, from the parent head to the
		// acknowledged commit; never for a command without a round.
		if cmd.ExternalReview == nil {
			return x, Unplanned
		}
		branch, _, err := r.target(ctx, cmd.ExternalReview.PublicationID)
		if err != nil {
			return x, Unavailable
		}
		x, e = publication.ExpectRepublish(cmd.Repository, branch, cmd.ExternalReview.ParentHeadSHA, receipt(1).SHA)
	case publication.EffectBranch:
		x, e = publication.ExpectBranch(cmd.Repository, publication.BranchName(cmd), receipt(1).SHA, cmd.SourceSHA)
	case publication.EffectPullRequest:
		branch := receipt(2)
		if branch.Branch != publication.BranchName(cmd) || branch.SHA != receipt(1).SHA {
			return x, Unplanned
		}
		x, e = publication.ExpectPullRequestWith(cmd.Repository, cmd.IssueNumber, branch.Branch, branch.SHA, c.PlanDigest, cmd.SourceSHA, cmd.VerificationMode)
	default:
		return x, Unplanned
	}
	if e != nil || x.RequestDigest != c.RequestDigest {
		return publication.Expectation{}, Unplanned
	}
	return x, ""
}

// target is the branch and pull request of the publication a republish
// fast-forwarded: the immutable published record's proof.
func (r *Reconciler) target(ctx context.Context, publicationID string) (string, int, error) {
	fact, e := r.DB.ReadPublishedRecord(ctx, publicationID)
	if e != nil {
		return "", 0, ErrRecovery
	}
	var proof store.PublicationProof
	if authority.DecodeStrict(fact.Proof, &proof) != nil || proof.PullRequest < 1 {
		return "", 0, ErrRecovery
	}
	return proof.Branch, proof.PullRequest, nil
}

// Recovered is the outcome of a republication recovered as pushed.
const Recovered = "recovered"

// RecoverRepublications finishes, as pushed, at most one settled
// republication whose fast-forward the journal shows applied but whose round
// was never recorded as pushed (store.ExternalRepublishRecoveries), and only
// when a fresh read-only observation shows the branch exactly at the
// journaled commit. Any other observation records nothing: the round stays
// unpushed and the merge keeps expecting the chain head. It is paced like
// reconciliation and reports false when nothing was attempted.
func (r *Reconciler) RecoverRepublications(ctx context.Context, observer Observer) (Step, bool, error) {
	if r == nil || r.DB == nil || observer == nil {
		return Step{}, false, ErrRecovery
	}
	candidates, e := r.DB.ExternalRepublishRecoveries(ctx, 16)
	if e != nil {
		return Step{}, false, ErrRecovery
	}
	key := func(c store.ExternalRepublishRecovery) string { return "recover:" + c.RequestID }
	r.mu.Lock()
	if r.failures == nil {
		r.failures, r.next = map[string]int{}, map[string]time.Time{}
	}
	now := r.now()
	var selected *store.ExternalRepublishRecovery
	for i := range candidates {
		if !now.Before(r.next[key(candidates[i])]) {
			selected = &candidates[i]
			break
		}
	}
	r.mu.Unlock()
	if selected == nil {
		return Step{}, false, nil
	}
	step := Step{publication.EffectRepublish, r.recover(ctx, observer, *selected)}
	r.mu.Lock()
	if step.Outcome == Recovered {
		delete(r.failures, key(*selected))
		delete(r.next, key(*selected))
	} else {
		r.failures[key(*selected)]++
		wait := maxRetry
		if n := r.failures[key(*selected)]; n < 6 {
			wait = min(firstRetry<<(n-1), maxRetry)
		}
		r.next[key(*selected)] = r.now().Add(wait)
	}
	r.mu.Unlock()
	logf := r.Log
	if logf == nil {
		logf = log.Printf
	}
	logf("publication recovery: effect=%s outcome=%s", step.Kind, step.Outcome)
	return step, true, nil
}

func (r *Reconciler) recover(ctx context.Context, observer Observer, c store.ExternalRepublishRecovery) string {
	ctx, cancel := context.WithTimeout(ctx, stepBudget)
	defer cancel()
	x, e := publication.ExpectRepublish(c.Repository, c.Branch, c.ParentHeadSHA, c.CommitSHA)
	if e != nil {
		return Unplanned
	}
	seen, e := observer.Observe(ctx, x)
	if e != nil {
		return Unavailable
	}
	if seen.State != publication.ObservedExact {
		return Mismatch
	}
	receipt := store.PublicationReceipt{Version: "ai-sdlc.publication-receipt/v1", Kind: publication.EffectRepublish, SHA: c.CommitSHA, Branch: c.Branch, PullRequest: c.PullRequest, Observed: true}
	if r.DB.RecoverRepublication(ctx, c, receipt) != nil {
		return Unavailable
	}
	return Recovered
}
