// Package repair describes one derivation of a rejected candidate. References
// are immutable evidence bindings, never execution authority or model policy.
//
// A repair has one of two kinds, and an issue derives at most one repair of
// either kind:
//   - review repair: an authenticated independent request for changes of a
//     verified candidate (ParentReviewID, FeedbackSHA256, BehaviorSHA256);
//   - verification repair: a "candidate-failed" verification refusal of the
//     candidate, with its recorded failure summary (FailureSHA256;
//     docs/operations/verification-repair.md).
package repair

import (
	"regexp"
	"unicode/utf8"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/failuresummary"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelmailbox"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/reviewresult"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

var candidateID = regexp.MustCompile(`^execution-[a-f0-9]{64}$`)
var reviewID = regexp.MustCompile(`^review-[a-f0-9]{64}$`)
var verificationID = regexp.MustCompile(`^verification-[a-f0-9]{64}$`)

// Reference binds a repair to its evidence. The review members are omitted
// for a verification repair and FailureSHA256 for a review repair, so the
// bytes and ID of every review repair reference are unchanged.
type Reference struct {
	ParentCandidateID string `json:"parentCandidateID"`
	ParentReviewID    string `json:"parentReviewID,omitempty"`
	VerificationID    string `json:"verificationID"`
	FeedbackSHA256    string `json:"feedbackSHA256,omitempty"`
	BehaviorSHA256    string `json:"behaviorSHA256,omitempty"`
	// FailureSHA256 is the SHA-256 of the refused verification's recorded
	// failure record (verification_failures.summary_digest).
	FailureSHA256      string `json:"failureSHA256,omitempty"`
	ParentTreeSHA256   string `json:"parentTreeSHA256"`
	OriginalTreeSHA256 string `json:"originalTreeSHA256"`
}

// Verification reports whether the reference names a verification refusal
// rather than a review. Valid decides whether it is well formed.
func (r Reference) Verification() bool { return r.FailureSHA256 != "" }

func (r Reference) Valid() bool {
	common := candidateID.MatchString(r.ParentCandidateID) && verificationID.MatchString(r.VerificationID) &&
		workspacebundle.ValidDigest(r.ParentTreeSHA256) && workspacebundle.ValidDigest(r.OriginalTreeSHA256) && r.ParentTreeSHA256 != r.OriginalTreeSHA256
	if r.Verification() {
		return common && workspacebundle.ValidDigest(r.FailureSHA256) && r.ParentReviewID == "" && r.FeedbackSHA256 == "" && r.BehaviorSHA256 == ""
	}
	return common && reviewID.MatchString(r.ParentReviewID) && workspacebundle.ValidDigest(r.FeedbackSHA256) && workspacebundle.ValidDigest(r.BehaviorSHA256)
}

// Assignment adds the private evidence as untrusted data and a previously
// derived call ceiling. It cannot authorize another repair or change criteria.
// A review repair carries the exact feedback; a verification repair carries
// the failure summary (test names, compiler error locations and their
// bounded compiler messages only), read
// through the authenticated record and filtered again for secrets.
type Assignment struct {
	Reference           Reference               `json:"reference"`
	Feedback            string                  `json:"feedback,omitempty"`
	FinalSHA256         string                  `json:"finalSHA256,omitempty"`
	VerificationFailure *failuresummary.Summary `json:"verificationFailure,omitempty"`
	RemainingCalls      int                     `json:"remainingCalls"`
}

func (a Assignment) Valid() bool {
	if !a.Reference.Valid() || a.RemainingCalls < 1 || a.RemainingCalls > modelmailbox.MaxRequests {
		return false
	}
	if a.Reference.Verification() {
		return a.Feedback == "" && a.FinalSHA256 == "" && a.VerificationFailure != nil && failuresummary.Valid(*a.VerificationFailure)
	}
	verdict, err := reviewresult.Verdict(a.Feedback)
	return a.VerificationFailure == nil && utf8.ValidString(a.Feedback) && err == nil && verdict == "request_changes" &&
		a.FinalSHA256 == authority.Digest([]byte(a.Feedback))
}
