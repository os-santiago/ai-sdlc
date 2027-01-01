package repair

import (
	"encoding/json"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// Stop is a durable rejection fact. Only its transport expires: a late relay
// may close failed work, but this fact never grants execution or new capacity.
type Stop struct {
	Version          string `json:"version"`
	Repository       string `json:"repository"`
	WorkItemID       string `json:"workItemID"`
	ReviewID         string `json:"reviewID"`
	FeedbackSHA256   string `json:"feedbackSHA256"`
	Reason           string `json:"reason"`
	UnstartedChildID string `json:"unstartedChildID,omitempty"`
}

func TerminalReason(reason string) bool {
	switch reason {
	case "not-authorized", "expired", "exhausted", "stale", "terminal-rejection":
		return true
	}
	return false
}
func (s Stop) ID() string { raw, _ := json.Marshal(s); return "rejection-" + authority.Digest(raw) }
func VerifyStop(p authority.Policy, receipt authority.Receipt, raw []byte) (Stop, error) {
	var s Stop
	if len(raw) < 1 || len(raw) > 4096 || authority.DecodeStrict(raw, &s) != nil || s.Version != "ai-sdlc.rejected-work/v1" || s.Repository != p.Repository || !workID.MatchString(s.WorkItemID) || !reviewID.MatchString(s.ReviewID) || !workspacebundle.ValidDigest(s.FeedbackSHA256) || !TerminalReason(s.Reason) ||
		(s.UnstartedChildID != "" && (!candidateID.MatchString(s.UnstartedChildID) || s.Reason != "expired")) || receipt.ID != s.ID() || p.VerifyReceipt(receipt, "orchestrator", "stop-rejected-work", raw) != nil {
		return Stop{}, ErrRepair
	}
	return s, nil
}

// VerificationStopVersion is the durable rejection fact of a verification
// repair decision. It shares the "stop-rejected-work" operation with Stop
// (same verifier-to-orchestrator closure edge); the version selects the
// evidence the orchestrator checks.
const VerificationStopVersion = "ai-sdlc.rejected-verification/v1"

// VerificationStop is Stop for a "candidate-failed" verification refusal:
// the refusal's verification and failure record digest instead of a review.
// It never grants execution or new capacity.
type VerificationStop struct {
	Version          string `json:"version"`
	Repository       string `json:"repository"`
	WorkItemID       string `json:"workItemID"`
	VerificationID   string `json:"verificationID"`
	FailureSHA256    string `json:"failureSHA256"`
	Reason           string `json:"reason"`
	UnstartedChildID string `json:"unstartedChildID,omitempty"`
}

// VerificationTerminalReason adds "no-test-report" (the manifest's
// verification has no per-test report, so nothing deterministic could detect
// a weakened test) to the review repair reasons.
func VerificationTerminalReason(reason string) bool {
	return reason == "no-test-report" || TerminalReason(reason)
}

func (s VerificationStop) ID() string {
	raw, _ := json.Marshal(s)
	return "rejection-" + authority.Digest(raw)
}

func VerifyVerificationStop(p authority.Policy, receipt authority.Receipt, raw []byte) (VerificationStop, error) {
	var s VerificationStop
	if len(raw) < 1 || len(raw) > 4096 || authority.DecodeStrict(raw, &s) != nil || s.Version != VerificationStopVersion || s.Repository != p.Repository ||
		!workID.MatchString(s.WorkItemID) || !verificationID.MatchString(s.VerificationID) || !workspacebundle.ValidDigest(s.FailureSHA256) || !VerificationTerminalReason(s.Reason) ||
		(s.UnstartedChildID != "" && (!candidateID.MatchString(s.UnstartedChildID) || s.Reason != "expired")) || receipt.ID != s.ID() ||
		p.VerifyReceipt(receipt, "orchestrator", "stop-rejected-work", raw) != nil {
		return VerificationStop{}, ErrRepair
	}
	return s, nil
}
