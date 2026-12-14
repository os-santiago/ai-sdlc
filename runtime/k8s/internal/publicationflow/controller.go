package publicationflow

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/publication"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/publicationrecovery"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/sourcefetch"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/verificationflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
	"strings"
	"sync"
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

// BaseReader reads the commit refs/heads/main points at, read-only.
// publication.Reader implements it with the release manager's credential.
type BaseReader interface {
	MainHead(context.Context) (string, error)
}

// ControllerError names the stage that stopped a publication. Class is the
// bounded writer class (publication.StopClass) when the stage is a forge
// write. For "tree-plan" it is the reason class of a terminal refusal
// (project.OutOfPublicationScope, project.DeltaTooLarge or "refused"), and
// for "source" it is "exhausted" once the source failure bound is reached
// (sourceFailed); both are recorded with store.RefusePublication, and without a class
// the request stays queued. For the "authority" stage before the claim it
// says which check refused: "current-<step>" (the first proof), "revision" (the authorizing
// revision after the source fetch), "recheck-<step>" (the proof re-read
// before the claim) or "changed" (the re-read proof differs), where <step>
// is one of ProofSteps. For "base" the class "moved" says main no longer
// equals the source before the claim (store.PublicationBaseMoved, recorded
// with store.RefusePublication); without it the request stays queued. For
// "pull-request" the class publication.StopBaseMoved says the forge created
// the planned pull request on a base that moved after that check: the
// effect is acknowledged and the request stops with the same reason.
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
	case "tree-plan":
		// A refusal recorded as terminal names its reason class.
		switch stopped.Class {
		case project.OutOfPublicationScope, project.DeltaTooLarge, "refused":
			return stopped.Stage + "-" + stopped.Class
		}
		return stopped.Stage
	case "source":
		if stopped.Class == "exhausted" {
			return "source-exhausted"
		}
		return stopped.Stage
	case "base":
		if stopped.Class == "moved" {
			return "base-moved"
		}
		return stopped.Stage
	case "configuration", "claim", "proof", "commit-proof", "round", "scope", "republish":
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
	case publication.StopTransport, publication.StopResponse, publication.StopMismatch, publication.StopFence, publication.StopBaseMoved, "status-invalid":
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
	return run(ctx, db, policy, review, id, writer, nil, fetchSource, time.Now, lookup{})
}

// RunRepublishing is Run with a republisher, which an external review repair
// candidate requires (its command carries ExternalReview). Without one such a
// candidate stops at "configuration"; no other candidate uses it.
func RunRepublishing(ctx context.Context, db *store.DB, policy verificationflow.PolicyLoader, review ReviewLoader, id string, writer Transport, republisher Republisher) (Proof, error) {
	return run(ctx, db, policy, review, id, writer, republisher, fetchSource, time.Now, lookup{})
}

func run(ctx context.Context, db *store.DB, policy verificationflow.PolicyLoader, review ReviewLoader, id string, writer Transport, republisher Republisher, fetch SourceLoader, now func() time.Time, look lookup) (proof Proof, err error) {
	if db == nil || policy == nil || review == nil || writer == nil || fetch == nil || now == nil {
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
	// A delta outside the bound manifest's publication policy is refused
	// before the source is fetched: the refusal needs only the delta and the
	// manifest, and it is deterministic, so it stops the request at once.
	if reason := scopeBeforeSource(policy, c, record.Delta); reason != "" {
		return proof, refuse(ctx, db, id, "tree-plan", reason, reason)
	}
	prepareCtx, stop := context.WithTimeout(ctx, 40*time.Second)
	source, e := fetch(prepareCtx, c.Repository, c.SourceSHA)
	stop()
	if e != nil {
		// A fetch failure may be transient: it is retried on the next polls.
		// Only failures that are not forge availability failures count, and
		// only MaxSourceAttempts of them over MinSourceFailureWindow stop the
		// request as source-unavailable.
		if sourceFailed(id, sourcefetch.Unavailable(e), now()) {
			return proof, refuse(ctx, db, id, "source", "exhausted", store.PublicationSourceUnavailable)
		}
		return proof, ControllerError{Stage: "source"}
	}
	sourceFetched(id)
	// The plan's manifest (scope and commit identity) must be the one bound by
	// the policy that authorized the command, not whatever manifest the
	// process holds after a concurrent reload.
	authorizing, _, _, e := policy()
	if e != nil || authorizing.Revision() != c.AuthorityRevision {
		return proof, ControllerError{Stage: "authority", Class: "revision"}
	}
	plan, e := publication.PrepareTree(c, authorizing.ProjectSHA256, source, record.Delta)
	if e != nil {
		// PrepareTree is deterministic for the pinned source, the
		// digest-bound delta and the authorizing manifest: a refusal now is a
		// refusal on every retry, so the request stops at once with its reason.
		// The one input it reads from the process is the installed manifest:
		// when a concurrent reload left it unbound to the authorizing policy,
		// the request stays queued for the next poll instead.
		if reason := publication.ScopeReason(e); reason != "" {
			return proof, refuse(ctx, db, id, "tree-plan", reason, reason)
		}
		if errors.Is(e, publication.ErrManifestUnbound) {
			return proof, ControllerError{Stage: "tree-plan"}
		}
		return proof, refuse(ctx, db, id, "tree-plan", "refused", store.PublicationTreePlanRefused)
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
	// The candidate is built on its source, and the merge (the merge
	// commit's first parent) and external review (its lineage) expect main
	// unchanged. When another change merged first, the pull request could
	// never merge as is, so the request stops here, before the claim and any
	// forge write, as a known outcome (issue #1265). A repair republication
	// fast-forwards an existing pull request instead and is not checked.
	if target == nil {
		if stop := baseMoved(ctx, look, c.SourceSHA); stop {
			return proof, refuse(ctx, db, id, "base", "moved", store.PublicationBaseMoved)
		}
	}
	claim, e := db.ClaimPublication(ctx, id, planDigest)
	if e != nil {
		return proof, ControllerError{Stage: "claim"}
	}
	ctx, stopClaim := context.WithDeadline(ctx, claim.Until)
	defer stopClaim()
	stage := "authority"
	// stopReason is the reason a failed claim is stopped with. It is
	// "uncertain" unless the failure is known: a pull request created on a
	// moved base, whose effect was acknowledged (store.PublicationBaseMoved).
	stopReason := "uncertain"
	defer func() {
		if recover() != nil {
			err = ControllerError{Stage: stage}
			stopReason = "uncertain"
		}
		if err != nil {
			proof = Proof{}
			cleanup, stop := context.WithTimeout(context.Background(), 3*time.Second)
			defer stop()
			// A schema without migration 0071 refuses base-moved; the stop
			// then falls back to uncertain, as before. The acknowledged
			// effect does not quarantine either way.
			if db.StopPublication(cleanup, claim, stopReason) != nil && stopReason != "uncertain" {
				_ = db.StopPublication(cleanup, claim, "uncertain")
			}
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
	// send makes one attempt of kind: the writer's pre-send fence (call 1)
	// journals a fresh intent, and call 2 re-checks authority after the
	// forge answered.
	send := func(kind string, invoke func(publication.WriteFence) (store.PublicationReceipt, error)) attempt {
		var a attempt
		transportFence := func(ctx context.Context, digest string) error {
			if !workspacebundle.ValidDigest(digest) {
				return publication.ErrPublication
			}
			a.calls++
			if a.calls == 1 {
				if fence(ctx) != nil {
					return publication.ErrPublication
				}
				var e error
				a.intent, e = db.BeginPublicationEffect(ctx, claim, kind, digest)
				if e != nil {
					return e
				}
				if fence(ctx) != nil {
					cleanup, stop := context.WithTimeout(context.Background(), 3*time.Second)
					defer stop()
					// Still in the writer's pre-send callback: transport has not started.
					_ = db.SealPublicationNotSent(cleanup, a.intent)
					return publication.ErrPublication
				}
				return nil
			}
			if a.calls != 2 || a.intent.RequestDigest != digest {
				return publication.ErrPublication
			}
			return fence(ctx)
		}
		a.receipt, a.err = invoke(transportFence)
		return a
	}
	acknowledge := func(a attempt, receipt store.PublicationReceipt) (store.PublicationReceipt, error) {
		if fence(ctx) != nil || db.AcknowledgePublicationEffect(ctx, a.intent, receipt) != nil || fence(ctx) != nil {
			return store.PublicationReceipt{}, publication.ErrPublication
		}
		return receipt, nil
	}
	// effect journals and sends kind. For a tree or commit (expect is set)
	// an ambiguous failure is resolved within the claim by reading the
	// expected content-addressed object (resolveByLookup).
	effect := func(kind string, invoke func(publication.WriteFence) (store.PublicationReceipt, error), expect func() (publication.Expectation, error)) (store.PublicationReceipt, error) {
		a := send(kind, invoke)
		if republishNotSent(a.err, a.calls, a.intent.Token != "") {
			// The republisher returned before its pre-send fence passed (the
			// branch had already moved, or the fence refused call 2): no write
			// was sent, so the intent is sealed and nothing is quarantined.
			cleanup, stop := context.WithTimeout(context.Background(), 3*time.Second)
			defer stop()
			_ = db.SealPublicationNotSent(cleanup, a.intent)
			return store.PublicationReceipt{}, publication.ErrPublication
		}
		for retried := false; ; retried = true {
			if a.err == nil && a.calls == 2 && a.intent.Token != "" && a.receipt.Kind == kind {
				return acknowledge(a, a.receipt)
			}
			if expect == nil || look.observer == nil || !lookupEligible(a, class) {
				return store.PublicationReceipt{}, publication.ErrPublication
			}
			x, state := resolveByLookup(ctx, look.observer, fence, a.intent, expect)
			switch state {
			case publication.ObservedExact:
				// The expected object exists: the same evidence the
				// creation response would have given (its SHA, and for a
				// commit its tree, parent, message and identity).
				look.logf("publication lookup: effect=%s outcome=%s", kind, ResolvedByLookup)
				class = ""
				return acknowledge(a, store.PublicationReceipt{Version: "ai-sdlc.publication-receipt/v1", Kind: kind, SHA: x.SHA})
			case publication.ObservedAbsent:
				// Proven absent: the attempt is recorded not sent and the
				// identical request is sent exactly once more, as a fresh
				// effect. A retry is never retried.
				if retried || db.RecordPublicationEffectAbsent(ctx, a.intent, x.SHA) != nil {
					look.logf("publication lookup: effect=%s outcome=%s", kind, lookupStays(retried, state))
					return store.PublicationReceipt{}, publication.ErrPublication
				}
				look.logf("publication lookup: effect=%s outcome=%s", kind, RetriedAfterAbsent)
				class = ""
				a = send(kind, invoke)
			default:
				look.logf("publication lookup: effect=%s outcome=%s", kind, lookupStays(retried, state))
				return store.PublicationReceipt{}, publication.ErrPublication
			}
		}
	}
	stage = "tree"
	if _, e := effect("tree", func(f publication.WriteFence) (store.PublicationReceipt, error) {
		sha, e := writer.CreateTree(ctx, f, plan)
		class = publication.StopClass(e)
		if e != nil || sha != plan.ExpectedTreeSHA {
			return store.PublicationReceipt{}, publication.ErrPublication
		}
		return store.PublicationReceipt{Version: "ai-sdlc.publication-receipt/v1", Kind: "tree", SHA: sha}, nil
	}, func() (publication.Expectation, error) {
		// The tree's identity is computed from the planned files.
		return publication.ExpectTree(plan, c.SourceSHA)
	}); e != nil {
		return proof, ControllerError{Stage: stage, Class: class}
	}
	stage = "commit"
	// A republished commit's only parent is the head it fast-forwards
	// (republishAuthority checked that the target's is the command's).
	parent := publication.CommitParent(c)
	written, e := effect("commit", func(f publication.WriteFence) (store.PublicationReceipt, error) {
		sha, e := writer.CreateCommit(ctx, f, plan, parent, claim.CommitTime)
		class = publication.StopClass(e)
		if e != nil || !workspacebundle.ValidSourceSHA(sha) {
			return store.PublicationReceipt{}, publication.ErrPublication
		}
		return store.PublicationReceipt{Version: "ai-sdlc.publication-receipt/v1", Kind: "commit", SHA: sha}, nil
	}, func() (publication.Expectation, error) {
		// The commit's identity is computed from the journaled request:
		// the plan's tree, message and identity, the parent, and the
		// claim's commit time as author and committer date.
		return publication.ExpectCommit(plan, parent, claim.CommitTime)
	})
	if e != nil {
		return proof, ControllerError{Stage: stage, Class: class}
	}
	commit := written.SHA
	if target != nil {
		stage = "republish"
		if _, e := effect("republish", func(f publication.WriteFence) (store.PublicationReceipt, error) {
			e := republisher.FastForward(ctx, f, target.Branch, target.ParentHeadSHA, commit)
			if e != nil {
				return store.PublicationReceipt{}, e
			}
			return store.PublicationReceipt{Version: "ai-sdlc.publication-receipt/v1", Kind: "republish", SHA: commit, Branch: target.Branch, PullRequest: target.PullRequest}, nil
		}, nil); e != nil {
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
	if _, e := effect("branch", func(f publication.WriteFence) (store.PublicationReceipt, error) {
		e := writer.CreateBranch(ctx, f, plan, commit)
		class = publication.StopClass(e)
		if e != nil {
			return store.PublicationReceipt{}, e
		}
		return store.PublicationReceipt{Version: "ai-sdlc.publication-receipt/v1", Kind: "branch", SHA: commit, Branch: plan.Branch}, nil
	}, nil); e != nil {
		return proof, ControllerError{Stage: stage, Class: class}
	}
	stage = "pull-request"
	number := 0
	// moved is set when the forge created the planned pull request on a base
	// that moved after the check before the claim (publication.StopBaseMoved).
	moved := false
	if _, e := effect("pull-request", func(f publication.WriteFence) (store.PublicationReceipt, error) {
		pr, e := writer.CreatePullRequest(ctx, f, plan, c.SourceSHA, commit, planDigest)
		class = publication.StopClass(e)
		known := e == nil || class == publication.StopBaseMoved
		if !known || pr.HeadSHA != commit || pr.Branch != plan.Branch || pr.Number < 1 {
			return store.PublicationReceipt{}, publication.ErrPublication
		}
		// A moved base is a known effect: the planned pull request exists
		// and its receipt is acknowledged like any other, so it never
		// quarantines publication; the request then stops below.
		moved = e != nil
		number = pr.Number
		return store.PublicationReceipt{Version: "ai-sdlc.publication-receipt/v1", Kind: "pull-request", SHA: commit, Branch: plan.Branch, PullRequest: number}, nil
	}, nil); e != nil {
		return proof, ControllerError{Stage: stage, Class: class}
	}
	if moved {
		// The pull request is on an old base: it is never published, so the
		// merge controller never selects it. The runtime closes nothing on
		// the forge; an operator closes it before re-delivering the issue
		// (docs/operations/publication-controller.md).
		look.logf("publication base check: effect=pull-request outcome=%s", publication.StopBaseMoved)
		stopReason = store.PublicationBaseMoved
		return proof, ControllerError{Stage: stage, Class: publication.StopBaseMoved}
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

// baseCheckBudget bounds the read of main before the claim.
const baseCheckBudget = 10 * time.Second

// baseMoved reports whether main is known to differ from source. Without a
// base reader, or when main cannot be read, it reports false and the
// publication proceeds exactly as before: a moved base is then still caught,
// as a known effect, by the pull request's creation response.
func baseMoved(ctx context.Context, look lookup, source string) bool {
	if look.base == nil {
		return false
	}
	read, stop := context.WithTimeout(ctx, baseCheckBudget)
	defer stop()
	head, e := look.base.MainHead(read)
	if e != nil || !workspacebundle.ValidSourceSHA(head) {
		look.logf("publication base check: outcome=unavailable")
		return false
	}
	if head == source {
		return false
	}
	look.logf("publication base check: outcome=%s", store.PublicationBaseMoved)
	return true
}

// scopeBeforeSource returns the reason (project.OutOfPublicationScope or
// project.DeltaTooLarge) when the command's delta is outside the publication
// policy of the manifest bound by the policy that authorized it, else "".
// Anything it cannot check (another policy revision, an unbound manifest, a
// delta that does not match its digest or decode) is left to the checks after
// the source fetch, which refuse it exactly as before.
func scopeBeforeSource(policy verificationflow.PolicyLoader, c publication.Command, delta []byte) string {
	authorizing, _, _, e := policy()
	if e != nil || authorizing.Revision() != c.AuthorityRevision || workspacebundle.Digest(delta) != c.DeltaSHA256 {
		return ""
	}
	manifest, ok := project.Bound(c.Repository, authorizing.ProjectSHA256)
	if !ok {
		return ""
	}
	d, e := candidate.Decode(delta)
	if e != nil {
		return ""
	}
	return publication.ScopeReason(publication.CheckScope(manifest.Publication, d))
}

// refuse records a terminal refusal of a queued publication
// (store.RefusePublication) and returns the stop naming class. When the
// record fails, the stop names only its stage and the request stays queued:
// the next poll reaches the same refusal again.
func refuse(ctx context.Context, db *store.DB, id, stage, class, reason string) error {
	if db.RefusePublication(ctx, id, reason) != nil {
		return ControllerError{Stage: stage}
	}
	forgetSource(id)
	return ControllerError{Stage: stage, Class: class}
}

// MaxSourceAttempts and MinSourceFailureWindow bound the source fetch
// failures of one queued publication in one release manager process. The
// fetch reads a pinned commit. A forge availability failure (a rate limit or
// a 5xx, sourcefetch.Unavailable) says nothing about that commit and is
// never counted: such a request stays queued until it expires, as before.
// Any other failure is counted, and the request stops as
// store.PublicationSourceUnavailable only after MaxSourceAttempts counted
// failures in a row that span at least MinSourceFailureWindow, so a short
// network outage cannot end reviewed work. A successful fetch forgets the
// count, and so does a restart; the request's expiry still bounds it.
const (
	MaxSourceAttempts      = 5
	MinSourceFailureWindow = 10 * time.Minute
)

type sourceFailure struct {
	count int
	first time.Time
}

// sourceFailures records counted source fetch failures by publication.
// Publications run one at a time, so it holds at most a few entries; it is
// bounded anyway.
var sourceFailures = struct {
	sync.Mutex
	count map[string]sourceFailure
}{count: map[string]sourceFailure{}}

// sourceFailed records a source fetch failure of id at now and reports
// whether the request has reached the bound. An availability failure
// (unavailable) is not counted.
func sourceFailed(id string, unavailable bool, now time.Time) bool {
	if unavailable {
		return false
	}
	sourceFailures.Lock()
	defer sourceFailures.Unlock()
	f, ok := sourceFailures.count[id]
	if !ok {
		if len(sourceFailures.count) >= 64 {
			clear(sourceFailures.count)
		}
		f.first = now
	}
	f.count++
	sourceFailures.count[id] = f
	return f.count >= MaxSourceAttempts && now.Sub(f.first) >= MinSourceFailureWindow
}

// sourceFetched resets the count after a successful fetch: only failures in
// a row count.
func sourceFetched(id string) { forgetSource(id) }

func forgetSource(id string) {
	sourceFailures.Lock()
	defer sourceFailures.Unlock()
	delete(sourceFailures.count, id)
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
	// that quarantines publication by a read-only forge observation. The
	// Observer alone also resolves an ambiguous tree or commit write within
	// its claim (resolveByLookup).
	Reconciler *publicationrecovery.Reconciler
	Observer   publicationrecovery.Observer
	// Base reads main before the claim: a request whose source is no longer
	// main stops there as base-moved, before any forge write. Nil skips the
	// check; a moved base is then still caught by the pull request's
	// creation response.
	Base BaseReader
	// Fetch reads the pinned source the plan is rebuilt from. Nil uses the
	// public source fetch; a test supplies a fixed snapshot instead.
	Fetch SourceLoader
	// Now is the clock of the source failure window (MinSourceFailureWindow).
	// Nil uses time.Now; a test supplies a controlled clock instead.
	Now func() time.Time
	// Log receives the bounded lookup lines of an ambiguous tree or commit
	// write (resolveByLookup). Nil uses log.Printf.
	Log func(string, ...any)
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
	now := r.Now
	if now == nil {
		now = time.Now
	}
	if _, e = run(ctx, r.DB, r.Policy, r.Review, id, r.Writer, r.Republisher, fetch, now, lookup{observer: r.Observer, log: r.Log, base: r.Base}); e != nil {
		return "publication-stopped", e
	}
	return "pull-request-published", nil
}
