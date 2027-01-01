// Package execution binds a durable worker request to signed orchestrator
// authority. It never creates Pods or executes generated code.
package execution

import (
	"encoding/json"
	"errors"
	"regexp"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repair"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

const Version = "ai-sdlc.execution-command/v1"
const MaxCommandBytes = 16 * 1024

var ErrAuthority = errors.New("execution authority denied")
var uuid = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)
var admissionID = regexp.MustCompile(`^admission-issue-[a-f0-9]{64}$`)

type Command struct {
	Version           string            `json:"version"`
	WorkItemID        string            `json:"workItemId"`
	Attempt           int               `json:"attempt"`
	Repository        string            `json:"repository"`
	IssueNumber       int               `json:"issueNumber"`
	Generation        int64             `json:"generation"`
	AdmissionID       string            `json:"admissionId"`
	SourceSHA         string            `json:"sourceSHA"`
	ProfileSHA256     string            `json:"profileSHA256"`
	AuthorityRevision string            `json:"authorityRevision"`
	ExpiresAt         int64             `json:"expiresAt"`
	Repair            *repair.Reference `json:"repair,omitempty"`
	// ExternalReview binds a generation to one recorded external review
	// repair round (docs/operations/external-review-repair.md). It is
	// omitted when nil, so the bytes and ID of every other command are
	// unchanged.
	ExternalReview *externalreview.Reference `json:"externalReview,omitempty"`
}

// MaxRepairAttempt is the highest attempt a review or verification repair
// child can have: 3, a repair of a repair child of the other kind under the
// per-kind repair budget (executor.MaxRepairsPerKind, issue #1876).
const MaxRepairAttempt = 3

// MaxExternalReviewAttempt is the highest attempt an external review repair
// child can have: one past an original (1) or repaired (2, or 3 under the
// per-kind repair budget) candidate, plus at most
// externalreview.MaxRoundsLimit chained rounds. The round bound itself is
// unchanged; only the attempt numbers start one higher after two repairs.
const MaxExternalReviewAttempt = MaxRepairAttempt + externalreview.MaxRoundsLimit

// BaseGenerationSeconds is the generation budget the original 20-minute
// command lifetime was sized for: 600 s of generation inside the original
// 720 s lifecycle claim (maxSeconds + 120 s), leaving HandoffSeconds for
// queueing, preparation and the verification handoff, which inherits this
// expiry.
const BaseGenerationSeconds = 600

// HandoffSeconds is the part of a command's lifetime beyond its lifecycle
// claim: queueing, preparation and the verification handoff.
const HandoffSeconds = 480

// CommandLifetime is the generation part of the signed execution command's
// window (CommandWindow adds the verification runs), and the worker's
// per-poll bound, for a reviewed generation budget: the lifecycle claim at the
// default 600 s budget (store.ClaimOverheadSeconds beyond it) plus
// HandoffSeconds, 22 minutes 20 seconds. A budget above 600 s extends both by
// the same number of seconds (27 minutes 20 seconds at 900 s, at most 42
// minutes 20 seconds at the 1,800 s maximum, executor.MaxGenerationSeconds),
// so a longer generation keeps the 480 s for preparation and handoff.
//
// startSeconds is the pod start a repository's generation toolchain adds to
// the lifecycle claim (StartSecondsFor). It extends the command by the same
// seconds, bounded by store.MaxStartSeconds, so the handoff keeps its 480 s;
// the longest command (47 minutes 20 seconds) stays under the one-hour
// bound every command verifier enforces, and under MaxRepairWindow, so a
// repair child gets the same window as its original attempt.
func CommandLifetime(maxSeconds, startSeconds int) time.Duration {
	start := max(0, min(startSeconds, store.MaxStartSeconds))
	claim := max(BaseGenerationSeconds, min(maxSeconds, executor.MaxGenerationSeconds)) + store.ClaimOverheadSeconds + start
	return time.Duration(claim+HandoffSeconds) * time.Second
}

// MaxCommandWindow bounds a signed execution command's whole window,
// generation and verification together (CommandWindow), below the one-hour
// bound every command verifier enforces (Verify, executor.Assignment), so a
// worker or verifier of the previous release still admits a command the
// orchestrator of this one signs.
const MaxCommandWindow = 55 * time.Minute

// MaxRepairWindow bounds a derived repair child's own execution window, below
// the one-hour bound every command verifier enforces.
const MaxRepairWindow = MaxCommandWindow

// CommandWindow is the signed execution command's window (issue #1852): the
// generation lifetime (CommandLifetime) plus verificationSeconds for the
// verification runs, at most MaxCommandWindow. The verification command
// inherits what is left of this window at the handoff (at most
// verification.MaxCommandAge), and its runs stop at that expiry; before
// #1852 only HandoffSeconds followed the lifecycle claim, so a generation
// that used its budget left a verification about seven minutes, less than
// one 600 s run repeated twice. verificationSeconds is
// VerificationSecondsFor the command's repository; it is clamped to
// [0, project.MaxVerificationSeconds], the verification command's own
// lifetime bound, so 0 keeps the generation lifetime exactly. Generation
// never gains time from it: its budget is the lifecycle claim (maxSeconds),
// not the expiry.
func CommandWindow(maxSeconds, startSeconds, verificationSeconds int) time.Duration {
	verify := time.Duration(max(0, min(verificationSeconds, project.MaxVerificationSeconds))) * time.Second
	return min(CommandLifetime(maxSeconds, startSeconds)+verify, MaxCommandWindow)
}

// VerificationSecondsFor is the verification part of a repository's command
// window (CommandWindow): the longest repository-tests run pod's deadline
// its reviewed manifest allows (project.Verification.LongestRunSeconds: the
// pulls, the import wait, the longest service readiness, every candidate
// repetition, the analysis and a margin), which is the bound the verifier's
// run loop enforces (runs-deadline). Only the manifest the policy with
// projectSHA256 binds counts; without one, or without a verification
// section, it is 0.
func VerificationSecondsFor(repository, projectSHA256 string) int {
	m, ok := project.BoundOrNone(repository, projectSHA256)
	if !ok || m.Verification == nil {
		return 0
	}
	return m.Verification.LongestRunSeconds()
}

// CommandWindowFor is CommandWindow for a repository under the manifest the
// policy with projectSHA256 binds: its toolchain start (StartSecondsFor) and
// its verification budget (VerificationSecondsFor). Every signed execution
// window is minted through it or RepairExpiryFor.
func CommandWindowFor(repository, projectSHA256 string, maxSeconds int) time.Duration {
	return CommandWindow(maxSeconds, StartSecondsFor(repository, projectSHA256), VerificationSecondsFor(repository, projectSHA256))
}

// RepairExpiryFor is RepairExpiry for a repository under the manifest the
// policy with projectSHA256 binds (see CommandWindowFor).
func RepairExpiryFor(now time.Time, repository, projectSHA256 string, maxSeconds int) int64 {
	return RepairExpiry(now, maxSeconds, StartSecondsFor(repository, projectSHA256), VerificationSecondsFor(repository, projectSHA256))
}

// RepairExpiry is the expiry of a repair child (review or external review)
// derived at now: the window any generation with this budget and its
// verification gets (CommandWindow), at most MaxRepairWindow. A child runs in its own window
// because its parent's window was sized for the parent's generation alone,
// and is mostly spent by that generation, its verification and its review
// before a repair is decided. The derivation itself must still happen while
// the parent's signed evidence is valid, and the child's calls and bytes stay
// within the bounds each derivation sets.
func RepairExpiry(now time.Time, maxSeconds, startSeconds, verificationSeconds int) int64 {
	return min(now.Add(CommandWindow(maxSeconds, startSeconds, verificationSeconds)).UnixMilli(), now.Add(MaxRepairWindow).UnixMilli())
}

// RepairStartSeconds is the part of a repair child's window its generation
// cannot use, at the worst case the lifecycle claim reserves: the Pod's
// readiness and the launcher's start wait and baseline before the generation,
// and the capture margin the launcher keeps after it (store.ClaimOverheadSeconds,
// 260 s), plus the repository's toolchain start.
func RepairStartSeconds(startSeconds int) int {
	return store.ClaimOverheadSeconds + max(0, min(startSeconds, store.MaxStartSeconds))
}

// StartSecondsFor is the lifecycle start a repository's executor pod adds:
// the toolchain image pull and copy when its reviewed manifest declares a
// generation toolchain, otherwise 0. Only the manifest the policy with
// projectSHA256 binds counts. It agrees with the claim that lifecycleBinding
// derives from the assignment.
func StartSecondsFor(repository, projectSHA256 string) int {
	if ToolchainFor(repository, projectSHA256) != nil {
		return executor.ToolchainStartSeconds
	}
	return 0
}

func (c Command) ID() string {
	raw, _ := json.Marshal(c)
	return "execution-" + authority.Digest(raw)
}

func Verify(p authority.Policy, receipt authority.Receipt, raw []byte, now time.Time) (Command, error) {
	var c Command
	if len(raw) == 0 || len(raw) > MaxCommandBytes || authority.DecodeStrict(raw, &c) != nil {
		return c, ErrAuthority
	}
	if c.Version != Version || !uuid.MatchString(c.WorkItemID) || c.Attempt < 1 || c.Attempt > 16 ||
		c.Repository != p.Repository || c.IssueNumber < 1 || c.IssueNumber > 2147483647 || c.Generation < 1 ||
		!admissionID.MatchString(c.AdmissionID) || !workspacebundle.ValidSourceSHA(c.SourceSHA) ||
		!workspacebundle.ValidDigest(c.ProfileSHA256) || c.AuthorityRevision != p.Revision() ||
		receipt.ID != c.ID() || !time.UnixMilli(c.ExpiresAt).After(now) ||
		time.UnixMilli(c.ExpiresAt).After(now.Add(time.Hour)) ||
		p.VerifyReceipt(receipt, "worker", "execute-work", raw) != nil {
		return Command{}, ErrAuthority
	}
	if c.ExternalReview != nil {
		// An external repair child is never a review repair, starts from an
		// earlier attempt's candidate and never outlives its round.
		r := c.ExternalReview
		if c.Repair != nil || c.Attempt < 2 || c.Attempt > MaxExternalReviewAttempt || !r.Valid() || r.StartCandidateID == c.ID() || c.ExpiresAt > r.DeadlineAt {
			return Command{}, ErrAuthority
		}
		return c, nil
	}
	// A repair child is attempt 2, or attempt 3 when it repairs a repair
	// child of the other kind under the per-kind budget (issue #1876; its
	// lineage and profile are checked where it is derived and prepared).
	if (c.Repair == nil && c.Attempt != 1) || (c.Repair != nil && (c.Attempt < 2 || c.Attempt > MaxRepairAttempt || !c.Repair.Valid() || c.Repair.ParentCandidateID == c.ID())) {
		return Command{}, ErrAuthority
	}
	return c, nil
}
