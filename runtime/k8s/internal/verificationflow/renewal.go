package verificationflow

import (
	"errors"
	"strings"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/verification"
)

// The renewal causes (issue #1861) name why a claim renewal or a fence of the
// runs failed, from a closed set, never a value: a stop such as runs-renew
// becomes runs-renew-<cause> in the stop line and the diagnostic.
const (
	// renewClaimBoundStale: the issue evidence stayed stale (failing intake
	// scans) until the evidence wait reached the claim's reserve
	// (evidenceWaitLimited): too little claim was left for another check.
	renewClaimBoundStale = "claim-bound-stale"
	// renewEvidenceStale: the evidence stayed stale until the wait's own
	// bound (intake.EvidenceRefreshWait) or the context ended it.
	renewEvidenceStale = "evidence-stale"
	// renewNoWaitStale: stale evidence where no wait is allowed (a no-wait
	// limit before every run is imported, fenceLimitReached before the
	// window).
	renewNoWaitStale = "no-wait-stale"
	// renewIssueObservationStale: scans complete, but none observed this
	// issue within the window (issueObservationStale).
	renewIssueObservationStale = "issue-observation-stale"
	// renewEvidenceUnavailable: the proof could not be read (an
	// observation, policy or manifest read failed), not refused.
	renewEvidenceUnavailable = "evidence-unavailable"
	// renewProofRefused: the current proof refused (a changed snapshot,
	// policy, receipt or candidate).
	renewProofRefused = "proof-refused"
	// renewProofChanged: the current proof passed but names another
	// command.
	renewProofChanged = "proof-changed"
	// renewClaimLost: the claim is no longer held (store.ErrVerificationClaimLost).
	renewClaimLost = "claim-lost"
	// renewClaimUnavailable: the claim's renewal or check failed for
	// another reason (identity, connection, timeout).
	renewClaimUnavailable = "claim-unavailable"
)

// renewalCauses is the closed set, for knownStage.
var renewalCauses = []string{renewClaimBoundStale, renewEvidenceStale, renewNoWaitStale, renewIssueObservationStale,
	renewEvidenceUnavailable, renewProofRefused, renewProofChanged, renewClaimLost, renewClaimUnavailable}

// renewalStop is a failed renewal or fence with its cause. It unwraps to
// verification.ErrVerification, so every caller refuses exactly as before.
type renewalStop struct{ cause string }

func (e renewalStop) Error() string { return "verification renewal failed: " + e.cause }
func (e renewalStop) Unwrap() error { return verification.ErrVerification }

// claimCause names a failed claim renewal or check (store).
func claimCause(err error) string {
	if errors.Is(err, store.ErrVerificationClaimLost) {
		return renewClaimLost
	}
	return renewClaimUnavailable
}

// proofCause names a fence's failed evidence wait (fenceWait): how stale
// evidence ended the wait, or why the proof was refused or unreadable.
func proofCause(err error) string {
	switch {
	case errors.As(err, new(fenceLimitReached)):
		return renewNoWaitStale
	case errors.As(err, new(evidenceWaitLimited)):
		return renewClaimBoundStale
	case errors.As(err, new(evidenceStale)):
		return renewEvidenceStale
	case errors.As(err, new(issueObservationStale)):
		return renewIssueObservationStale
	case errors.Is(err, store.ErrObservationUnavailable):
		return renewEvidenceUnavailable
	}
	return renewProofRefused
}

// renewalCause is the cause a failed renewal or fence carries, or "" for an
// error without one.
func renewalCause(err error) string {
	var stop renewalStop
	if errors.As(err, &stop) {
		return stop.cause
	}
	if errors.As(err, new(fenceLimitReached)) {
		return renewNoWaitStale
	}
	return ""
}

// renewalStage is stage with the cause err carries (stage-<cause>), or stage
// alone when it carries none.
func renewalStage(stage string, err error) string {
	if cause := renewalCause(err); cause != "" {
		return stage + "-" + cause
	}
	return stage
}

// renewalBase is a stage without its renewal cause, and whether it had one.
func renewalBase(stage string) (string, bool) {
	for _, cause := range renewalCauses {
		if base, ok := strings.CutSuffix(stage, "-"+cause); ok {
			return base, true
		}
	}
	return stage, false
}

// renewalStageBase reports whether a stage named with a renewal cause names
// one of the steps that carry one: runs-renew, or a run's import-renew or
// import-fence.
func renewalStageBase(base string) bool {
	if base == "runs-renew" {
		return true
	}
	kind, step, ok := strings.Cut(base, "-")
	if !ok || (step != "import-renew" && step != "import-fence") {
		return false
	}
	switch kind {
	case "baseline", "candidate", "tests":
		return true
	}
	return false
}

// fenceOutcome is a fence's refusal after its wait returned current and e: a
// limit's own refusal (fenceLimitReached) as is, so the runs' loop can tell
// the window's refusal from any other; every other refusal names its cause
// (renewalStop, issue #1861) and still refuses as verification.ErrVerification:
// a refused or stale proof, a proof for another command, or a claim that
// check reports as no longer held. check runs only after the proof passed.
func fenceOutcome(current, c verification.Command, e error, check func() error) error {
	var limited fenceLimitReached
	if errors.As(e, &limited) {
		return limited
	}
	if e != nil {
		return renewalStop{proofCause(e)}
	}
	if current != c {
		return renewalStop{renewProofChanged}
	}
	if e := check(); e != nil {
		return renewalStop{claimCause(e)}
	}
	return nil
}

// renewThenFence renews the claim (renew) once 150 s or less of it are left,
// naming a failed renewal by its claim cause, then runs the fence; with more
// left it does neither.
func renewThenFence(left time.Duration, renew func() error, fence func() error) error {
	if left > 150*time.Second {
		return nil
	}
	if e := renew(); e != nil {
		return renewalStop{claimCause(e)}
	}
	return fence()
}
