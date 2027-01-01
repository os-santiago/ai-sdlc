package mergegate

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// Expected must come from a checked terminal publication record, not an issue
// field or unauthenticated caller. This collector alone does not verify it.
//
// Lineage is the head's recorded parent chain when the head is the result of
// recorded external review (or CI-failure repair) rounds
// (store.ExternalReviewMergeTarget): comma-separated commit SHAs, nearest
// first, from the head's immediate parent (the previous round's result, or the
// published commit for round 1) back to the published commit, whose only
// parent is BaseSHA. It is empty for the published commit itself, whose only
// parent is BaseSHA, and omitted from JSON then, so the expectation, gate and
// merge command of a publication without rounds stay byte-identical.
type Expected struct {
	Repository                        string
	PullRequest                       int
	HeadSHA, BaseSHA, TreeSHA, Branch string
	Lineage                           string `json:",omitempty"`
}

// MaxLineageDepth bounds Expected.Lineage. It equals
// externalreview.MaxRoundsLimit: the third round's result has the second
// round's result, the first round's result and the published commit behind
// it.
const MaxLineageDepth = 3

// Parents returns the recorded lineage, nearest first, or nil when the head is
// the published commit. ok is false for a malformed lineage: more than
// MaxLineageDepth commits, or an invalid or repeated SHA, or one naming the
// head or the base.
func (e Expected) Parents() (parents []string, ok bool) {
	if e.Lineage == "" {
		return nil, true
	}
	parents = strings.Split(e.Lineage, ",")
	if len(parents) > MaxLineageDepth {
		return nil, false
	}
	seen := map[string]bool{e.HeadSHA: true, e.BaseSHA: true}
	for _, sha := range parents {
		if !workspacebundle.ValidSourceSHA(sha) || seen[sha] {
			return nil, false
		}
		seen[sha] = true
	}
	return parents, true
}

// LineageOf encodes a recorded parent chain, nearest first, as
// Expected.Lineage.
func LineageOf(parents []string) string { return strings.Join(parents, ",") }

type RequiredCheck struct {
	Context string
	AppID   int64
}

// Policy is reviewed installation configuration, outside generated workspaces.
type Policy struct {
	Repository string `json:"Repository"`
	Name       string `json:"Name,omitempty"`
	RulesetID  int
	Required   []RequiredCheck
}

//go:embed homedir-policy.json
var pilotManifest []byte

//go:embed saferus-policy.json
var saferusManifest []byte

func PilotPolicy() Policy {
	return PolicyForRepository(project.Homedir, "")
}

// PolicyForRepository returns the merge policy for a repository: the compiled
// policy of a built-in reference, otherwise the merge settings of the
// manifest the authorizing policy binds (projectSHA256 is that policy's
// ProjectSHA256), never another policy load's manifest.
func PolicyForRepository(repository, projectSHA256 string) Policy {
	var raw []byte
	switch repository {
	case project.Homedir:
		raw = pilotManifest
	case project.Saferus:
		raw = saferusManifest
	default:
		// Other repositories take their merge policy from the
		// policy-bound project manifest.
		m, ok := project.Bound(repository, projectSHA256)
		// Only values the merge gate enforces today are accepted: strict
		// required checks, resolved threads, no human approval count and
		// the main branch.
		if !ok || m.Merge.RulesetID > 2147483647 || !m.Merge.StrictChecks || !m.Merge.ResolveThreads ||
			m.Merge.HumanApprovals != 0 || m.BaseBranch != "main" {
			return Policy{}
		}
		p := Policy{Repository: m.Repository, RulesetID: int(m.Merge.RulesetID)}
		for _, c := range m.Merge.Required {
			p.Required = append(p.Required, RequiredCheck{Context: c.Context, AppID: c.AppID})
		}
		return p
	}
	var p Policy
	if json.Unmarshal(raw, &p) != nil {
		return Policy{}
	}
	return p
}

type Observation struct {
	MergeAuthorized bool      `json:"mergeAuthorized"`
	Expected        Expected  `json:"expected"`
	PolicySHA256    string    `json:"policySHA256"`
	ChecksSHA256    string    `json:"checksSHA256"`
	ReviewsSHA256   string    `json:"reviewsSHA256"`
	ObservedAt      time.Time `json:"observedAt"`
	Ready           bool      `json:"ready"`
	Reasons         []string  `json:"reasons"`
	// UnresolvedThreads counts the pull request's unresolved review threads
	// (at most 100). It is nonzero when Reasons holds
	// "review-threads-unresolved" and the count is known, so a ready gate
	// omits it.
	UnresolvedThreads int `json:"unresolvedThreads,omitempty"`
	// UnresolvedThreadsUnknown is set with "review-threads-unresolved" when
	// the pull request has more than 100 review threads: the gate cannot see
	// them all, waits on them and reports no count (UnresolvedThreads 0).
	UnresolvedThreadsUnknown bool `json:"unresolvedThreadsUnknown,omitempty"`
	// RequiredCheckFailed is set, with "checks-not-passed", when a required
	// check on the expected head failed for good: no run of that name is
	// pending or succeeded, and the newest concluded failure, timed_out,
	// action_required or startup_failure (see requiredFailed; cancelled
	// keeps waiting). Required commit statuses are not judged: they only
	// wait. It is terminal for the merge request, not a wait: the
	// merge controller stops the publication with ReasonRequiredCheckFailed
	// instead of waiting until its authority expires. A ready gate never
	// carries it.
	RequiredCheckFailed bool `json:"requiredCheckFailed,omitempty"`
	// NonRequiredCheckFailed is set, with "checks-not-passed", when the
	// head's checks are held only by checks that are not required and
	// failed for good (issue #1502): every required check passed, every
	// commit status passed, and every other check either passed or failed
	// for good, as requiredFailed judges a required check. Under the
	// manifest's strictChecks such a head never turns ready by waiting, so
	// the merge controller classifies the failures (internal/checkretry)
	// and re-runs or stops instead of holding the lane. It never holds
	// together with RequiredCheckFailed, and a ready gate never carries it.
	NonRequiredCheckFailed bool `json:"nonRequiredCheckFailed,omitempty"`
	// FailedAt is set with RequiredCheckFailed or NonRequiredCheckFailed:
	// the newest completion time (UTC) of the runs that make the head fail
	// for good, from the same snapshot of the head's checks as the flag and
	// ChecksSHA256. The merge controller's windows count from it, so they
	// never depend on a later forge read that may fail (issue #1589).
	FailedAt time.Time `json:"failedAt,omitzero"`
	// InfraRetryRuns is set only on the gate of an infrastructure re-run
	// record (issue #1358, store.MergeJournal.RecordInfraRetry), never by
	// Collect: the GitHub Actions workflow runs whose failed jobs the merge
	// controller re-runs, each with the run attempt its jobs failed on. A
	// later failure on a newer attempt is the re-run's own failure; one
	// still on the recorded attempt is the run that was re-run. The journal
	// admits it on that record only.
	InfraRetryRuns []RunAttempt `json:"infraRetryRuns,omitempty"`
}

// RunAttempt names one attempt of a GitHub Actions workflow run.
type RunAttempt struct {
	RunID   int64 `json:"runID"`
	Attempt int64 `json:"attempt"`
}

// The closed set of reasons an observation may carry. Each names one blocker.
const (
	ReasonNativeMergeNotReady          = "native-merge-not-ready"
	ReasonNativeProtectionInsufficient = "native-protection-insufficient"
	ReasonChecksNotPassed              = "checks-not-passed"
	ReasonChangesRequested             = "review-changes-requested"
	ReasonThreadsUnresolved            = "review-threads-unresolved"
)

// ReasonRequiredCheckFailed is the merge stop reason of an observation with
// RequiredCheckFailed. It is not a wait reason, so it is not in Reasons.
const ReasonRequiredCheckFailed = "required-check-failed"

// Reasons lists every reason Collect can report.
var Reasons = []string{ReasonNativeProtectionInsufficient, ReasonChecksNotPassed, ReasonChangesRequested, ReasonThreadsUnresolved, ReasonNativeMergeNotReady}

var branch = regexp.MustCompile(`^ai-sdlc/issue-[1-9][0-9]{0,9}-[a-f0-9]{32}$`)

func (p Policy) valid() bool {
	if !project.Supported(p.Repository) || p.RulesetID <= 0 || len(p.Required) < 1 || len(p.Required) > 16 {
		return false
	}
	seen := map[string]bool{}
	for _, v := range p.Required {
		if v.Context == "" || len(v.Context) > 256 || v.AppID <= 0 || seen[v.Context] {
			return false
		}
		seen[v.Context] = true
	}
	return true
}

type pull struct {
	Number                   int    `json:"number"`
	State                    string `json:"state"`
	Draft, Merged, Mergeable *bool
	MergeableState           string `json:"mergeable_state"`
	Head, Base               struct {
		Ref, SHA string
		Repo     struct {
			FullName      string `json:"full_name"`
			DefaultBranch string `json:"default_branch"`
		}
	}
}

func (p pull) matches(e Expected, repository string) bool {
	return p.Number == e.PullRequest && p.State == "open" && p.Draft != nil && !*p.Draft && p.Merged != nil && !*p.Merged && p.Head.SHA == e.HeadSHA && p.Head.Ref == e.Branch && p.Head.Repo.FullName == repository && p.Base.SHA == e.BaseSHA && p.Base.Ref == "main" && p.Base.Repo.FullName == repository && p.Base.Repo.DefaultBranch == "main"
}

// closed reports an authenticated observation of the expected pull request,
// same head branch and commit, that is no longer open: ErrClosed when it was
// closed unmerged, ErrMergedOutside when something other than this controller
// merged it. Anything else is not a closure and returns nil.
func (p pull) closed(e Expected, repository string) error {
	if p.Number != e.PullRequest || p.State != "closed" || p.Merged == nil || p.Head.SHA != e.HeadSHA || p.Head.Ref != e.Branch || p.Head.Repo.FullName != repository || p.Base.Ref != "main" || p.Base.Repo.FullName != repository {
		return nil
	}
	if *p.Merged {
		return ErrMergedOutside
	}
	return ErrClosed
}

// Denial reasons: the closed set of bounded, non-secret codes naming the
// check that made Collect refuse an observation (DenialReason). They never
// carry a response body, URL, credential or forge text.
const (
	DenialInputInvalid           = "input-invalid"
	DenialPullRequestUnavailable = "pull-request-unavailable"
	DenialPullRequestMismatch    = "pull-request-mismatch"
	DenialHeadCommitUnavailable  = "head-commit-unavailable"
	DenialHeadCommitMismatch     = "head-commit-mismatch"
	DenialHeadTreeMismatch       = "head-tree-mismatch"
	DenialHeadParentMismatch     = "head-parent-mismatch"
	DenialLineageUnavailable     = "lineage-unavailable"
	DenialLineageMismatch        = "lineage-mismatch"
	DenialProtectionUnavailable  = "protection-unavailable"
	DenialChecksUnavailable      = "checks-unavailable"
	DenialReviewsUnavailable     = "reviews-unavailable"
	DenialChecksChanged          = "checks-changed"
	DenialReviewsChanged         = "reviews-changed"
	DenialProtectionChanged      = "protection-changed"
	DenialPullRequestChanged     = "pull-request-changed"
	DenialDeadline               = "deadline"
)

// Denials lists every reason a DenialError may carry.
var Denials = []string{DenialInputInvalid, DenialPullRequestUnavailable, DenialPullRequestMismatch, DenialHeadCommitUnavailable, DenialHeadCommitMismatch, DenialHeadTreeMismatch, DenialHeadParentMismatch, DenialLineageUnavailable, DenialLineageMismatch, DenialProtectionUnavailable, DenialChecksUnavailable, DenialReviewsUnavailable, DenialChecksChanged, DenialReviewsChanged, DenialProtectionChanged, DenialPullRequestChanged, DenialDeadline}

// DenialError is a refused observation: errors.Is(err, ErrGate) holds, and
// Reason names the check that refused it, one of Denials.
type DenialError struct{ Reason string }

func (e DenialError) Error() string { return ErrGate.Error() + ": " + e.Reason }
func (e DenialError) Unwrap() error { return ErrGate }

// DenialReason names the check that refused an observation: a reason of
// Denials, "" for an error that is not a gate denial, and "unknown" for a
// denial outside the closed set.
func DenialReason(err error) string {
	var denial DenialError
	if !errors.As(err, &denial) {
		return ""
	}
	if !slices.Contains(Denials, denial.Reason) {
		return "unknown"
	}
	return denial.Reason
}

type commitObservation struct {
	SHA     string
	Tree    struct{ SHA string }
	Parents []struct{ SHA string }
}

// lineage verifies the recorded lineage on the forge, commit by commit: each
// recorded commit has exactly one parent, the next recorded commit, and the
// last one (the published commit) has the base as its only parent.
func (c *Client) lineage(ctx context.Context, e Expected, parents []string) string {
	for i, sha := range parents {
		next := e.BaseSHA
		if i+1 < len(parents) {
			next = parents[i+1]
		}
		var commit commitObservation
		if c.read(ctx, c.repoPath("/git/commits/"+sha), nil, &commit) != nil {
			return DenialLineageUnavailable
		}
		if commit.SHA != sha || len(commit.Parents) != 1 || commit.Parents[0].SHA != next {
			return DenialLineageMismatch
		}
	}
	return ""
}

// Collect observes the expected pull request. The head must have exactly one
// parent, the one its recorded lineage proves: the base for the published
// commit, the nearest commit of Expected.Lineage for a round result, whose
// recorded chain is then verified back to the published commit on the base
// (lineage). The pull request's base must still be BaseSHA. Every refusal is a DenialError naming the check.
func (c *Client) Collect(ctx context.Context, e Expected, p Policy) (Observation, error) {
	deny := func(reason string) (Observation, error) { return Observation{}, DenialError{Reason: reason} }
	if c == nil || c.http == nil || !project.Supported(c.repository) || p.Repository != c.repository || e.Repository != c.repository || e.PullRequest < 1 || e.PullRequest > 2147483647 || !workspacebundle.ValidSourceSHA(e.HeadSHA) || !workspacebundle.ValidSourceSHA(e.BaseSHA) || !workspacebundle.ValidSourceSHA(e.TreeSHA) || !branch.MatchString(e.Branch) || !p.valid() {
		return deny(DenialInputInvalid)
	}
	parents, ok := e.Parents()
	if !ok {
		return deny(DenialInputInvalid)
	}
	parent := e.BaseSHA
	if len(parents) > 0 {
		parent = parents[0]
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	var first pull
	if c.read(ctx, c.repoPath("/pulls/"+number(e.PullRequest)), nil, &first) != nil {
		return deny(DenialPullRequestUnavailable)
	}
	if closed := first.closed(e, c.repository); closed != nil {
		return Observation{}, closed
	}
	if !first.matches(e, c.repository) {
		return deny(DenialPullRequestMismatch)
	}
	reasons := map[string]bool{}
	if first.Mergeable == nil || !*first.Mergeable || first.MergeableState != "clean" {
		reasons[ReasonNativeMergeNotReady] = true
	}
	var commit commitObservation
	switch {
	case c.read(ctx, c.repoPath("/git/commits/"+e.HeadSHA), nil, &commit) != nil:
		return deny(DenialHeadCommitUnavailable)
	case commit.SHA != e.HeadSHA:
		return deny(DenialHeadCommitMismatch)
	case commit.Tree.SHA != e.TreeSHA:
		return deny(DenialHeadTreeMismatch)
	case len(commit.Parents) != 1 || commit.Parents[0].SHA != parent:
		return deny(DenialHeadParentMismatch)
	}
	if len(parents) > 0 {
		if reason := c.lineage(ctx, e, parents); reason != "" {
			return deny(reason)
		}
	}
	policyDigest, required, safe, err := c.nativePolicy(ctx, p)
	if err != nil {
		return deny(DenialProtectionUnavailable)
	}
	if !safe {
		reasons[ReasonNativeProtectionInsufficient] = true
	}
	checks, digest, err := c.checks(ctx, e.HeadSHA, required)
	if err != nil {
		return deny(DenialChecksUnavailable)
	}
	if !checks.Ready {
		reasons[ReasonChecksNotPassed] = true
	}
	reviews, reviewDigest, err := c.reviews(ctx, e)
	if err != nil {
		return deny(DenialReviewsUnavailable)
	}
	if reviews.ChangesRequested {
		reasons[ReasonChangesRequested] = true
	}
	if reviews.UnresolvedThreads > 0 || reviews.ThreadsTruncated {
		reasons[ReasonThreadsUnresolved] = true
	}
	// A ready snapshot cannot silently retain checks or feedback which changed
	// while other evidence was being collected. Native protection remains the
	// final atomic guard; this observation is never a merge capability.
	latestChecks, latestChecksDigest, err := c.checks(ctx, e.HeadSHA, required)
	if err != nil {
		return deny(DenialChecksUnavailable)
	}
	if latestChecks != checks || latestChecksDigest != digest {
		return deny(DenialChecksChanged)
	}
	latestReviews, latestReviewsDigest, err := c.reviews(ctx, e)
	if err != nil {
		return deny(DenialReviewsUnavailable)
	}
	if latestReviews != reviews || latestReviewsDigest != reviewDigest {
		return deny(DenialReviewsChanged)
	}
	// Re-observe mutable identities and protection after the bounded collection.
	latestDigest, _, latestSafe, err := c.nativePolicy(ctx, p)
	if err != nil {
		return deny(DenialProtectionUnavailable)
	}
	if latestDigest != policyDigest || latestSafe != safe {
		return deny(DenialProtectionChanged)
	}
	var latest pull
	if c.read(ctx, c.repoPath("/pulls/"+number(e.PullRequest)), nil, &latest) != nil {
		return deny(DenialPullRequestUnavailable)
	}
	if !latest.matches(e, c.repository) {
		return deny(DenialPullRequestChanged)
	}
	if latest.Mergeable == nil || !*latest.Mergeable || latest.MergeableState != "clean" {
		reasons[ReasonNativeMergeNotReady] = true
	}
	if ctx.Err() != nil {
		return deny(DenialDeadline)
	}
	list := []string{}
	for reason := range reasons {
		list = append(list, reason)
	}
	sort.Strings(list)
	return Observation{Expected: e, PolicySHA256: policyDigest, ChecksSHA256: digest, ReviewsSHA256: reviewDigest, ObservedAt: time.Now().UTC(), Ready: len(list) == 0, Reasons: list, UnresolvedThreads: reviews.UnresolvedThreads, UnresolvedThreadsUnknown: reviews.ThreadsTruncated, RequiredCheckFailed: checks.Failed && !checks.Ready, NonRequiredCheckFailed: checks.NonRequiredFailed && !checks.Failed && !checks.Ready, FailedAt: checks.FailedAt}, nil
}
func digest(v any) string { raw, _ := json.Marshal(v); return authority.Digest(raw) }
