// Package repair describes one derivation of a rejected candidate. References
// are immutable evidence bindings, never execution authority or model policy.
//
// A repair has one of two kinds, and an issue derives at most one repair of
// either kind:
//   - review repair: an authenticated independent request for changes of a
//     verified candidate (ParentReviewID, FeedbackSHA256, BehaviorSHA256);
//   - verification repair: a "candidate-failed" verification refusal of the
//     candidate, with its recorded failure summary, a "candidate-analysis"
//     refusal, with its recorded analysis summary (issue #1872), or a missing-tests
//     refusal ("no-test-change" or "no-failing-test"), a publication scope
//     refusal ("out-of-publication-scope" or "delta-too-large") or a module
//     mismatch refusal ("module-mismatch"), with fixed feedback
//     (FailureSHA256; docs/operations/verification-repair.md).
package repair

import (
	"regexp"
	"unicode/utf8"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/failuresummary"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelmailbox"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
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

// NoChangeStage is the enumerated stop of a verification repair whose
// generator finished cleanly without changing the refused candidate (SCC exit
// 10, candidate.NoChangeExitCode). The repair left nothing to verify and the
// work ends; the worker logs it and the flow console shows it instead of the
// bare worker exit code.
const NoChangeStage = "repair-no-change"

// MissingTestsRefusals are the verification refusals that mean "the
// candidate's tests do not demonstrate the change": it changed no test file
// ("no-test-change"), or none of its tests fails on the base code
// ("no-failing-test"). With verification repair enabled, such a refusal is
// repairable once, like "candidate-failed", but its repair receives only a
// fixed, trusted feedback text: nothing derived from the candidate.
var MissingTestsRefusals = []string{"no-test-change", "no-failing-test"}

// MissingTestsRefusal reports whether reason is one of MissingTestsRefusals.
func MissingTestsRefusal(reason string) bool {
	return reason == MissingTestsRefusals[0] || reason == MissingTestsRefusals[1]
}

// PublicationScopeRefusals are the verification refusals of a candidate
// outside the bound manifest's publication policy (project.
// OutOfPublicationScope, project.DeltaTooLarge; publication.CheckScope),
// decided before any verification pod runs. Publication would refuse such a
// candidate whatever its tests show. With verification repair enabled, such a
// refusal is repairable once like a missing-tests refusal: its repair
// receives fixed feedback naming the reason class and the manifest's own
// publication patterns and limits, never a path or anything else derived from
// the candidate.
var PublicationScopeRefusals = []string{project.OutOfPublicationScope, project.DeltaTooLarge}

// PublicationScopeRefusal reports whether reason is one of
// PublicationScopeRefusals.
func PublicationScopeRefusal(reason string) bool {
	return reason == PublicationScopeRefusals[0] || reason == PublicationScopeRefusals[1]
}

// ModuleMismatchRefusal reports whether reason is the verification refusal
// of a candidate that changes only modules other than the one its issue
// explicitly declares (project.ModuleMismatch, issue #1353), decided before
// any verification pod runs. With verification repair enabled it is
// repairable once like a publication scope refusal: its repair receives
// fixed feedback naming the declared module, which the executor reads from
// the issue's own declaration (scopefit.DeclaredModule), never anything
// derived from the candidate.
func ModuleMismatchRefusal(reason string) bool { return reason == project.ModuleMismatch }

// AnalysisRefusal is the verification refusal of a candidate whose analysis
// command (verification.analysis) passed on the base and failed on the
// candidate ("candidate-analysis", issue #1872). With verification repair
// enabled it is repairable once with an analysis summary: the failed
// commands' indexes and exit codes and, for a known tool, the locations and
// rule codes it reported in files the candidate changed, never a message.
const AnalysisRefusal = "candidate-analysis"

// summaryRefusal is "candidate-failed" (store.VerificationFailureReason; the
// store imports this package, so the literal is repeated and a test holds
// them equal).
const summaryRefusal = "candidate-failed"

// SummaryRefusal reports whether reason is a repairable verification refusal
// whose repair receives a failure summary read from the candidate's runs:
// "candidate-failed" or "candidate-analysis".
func SummaryRefusal(reason string) bool { return reason == summaryRefusal || reason == AnalysisRefusal }

// SummaryShape reports whether a failure summary has the shape its refusal
// reason admits, wherever a failure record or a repair feedback row is read:
// a "candidate-failed" summary never lists analysis failures, a
// "candidate-analysis" summary lists them and nothing else (failuresummary.
// Valid keeps an analysis summary otherwise empty), and a fixed-feedback
// refusal's is exactly empty. Any other reason has none.
func SummaryShape(reason string, s failuresummary.Summary) bool {
	switch {
	case reason == summaryRefusal:
		return !failuresummary.HasAnalysis(s)
	case reason == AnalysisRefusal:
		return failuresummary.HasAnalysis(s)
	case FixedFeedbackRefusal(reason):
		return failuresummary.IsEmpty(s)
	}
	return false
}

// FixedFeedbackRefusal reports whether reason is a repairable verification
// refusal whose repair gets fixed feedback selected by the reason and an
// empty failure summary: a missing-tests, a publication scope or a module
// mismatch refusal.
func FixedFeedbackRefusal(reason string) bool {
	return MissingTestsRefusal(reason) || PublicationScopeRefusal(reason) || ModuleMismatchRefusal(reason)
}

// Assignment adds the private evidence as untrusted data and a previously
// derived call ceiling. It cannot authorize another repair or change criteria.
// A review repair carries the exact feedback. A verification repair of a
// "candidate-failed" refusal carries the failure summary (test names,
// compiler error locations and their bounded compiler messages only), read
// through the authenticated record and filtered again for secrets; one of a
// missing-tests or publication scope refusal (FixedFeedbackRefusal) carries
// only that refusal's reason (Refusal), which
// selects a fixed feedback text, and no summary. Refusal is omitted for
// "candidate-failed", so those assignment bytes are unchanged.
type Assignment struct {
	Reference           Reference               `json:"reference"`
	Feedback            string                  `json:"feedback,omitempty"`
	FinalSHA256         string                  `json:"finalSHA256,omitempty"`
	VerificationFailure *failuresummary.Summary `json:"verificationFailure,omitempty"`
	Refusal             string                  `json:"refusal,omitempty"`
	RemainingCalls      int                     `json:"remainingCalls"`
}

func (a Assignment) Valid() bool {
	if !a.Reference.Valid() || a.RemainingCalls < 1 || a.RemainingCalls > modelmailbox.MaxRequests {
		return false
	}
	if a.Reference.Verification() {
		if a.Feedback != "" || a.FinalSHA256 != "" {
			return false
		}
		if a.Refusal != "" {
			return FixedFeedbackRefusal(a.Refusal) && a.VerificationFailure == nil
		}
		return a.VerificationFailure != nil && failuresummary.Valid(*a.VerificationFailure)
	}
	verdict, err := reviewresult.Verdict(a.Feedback)
	return a.VerificationFailure == nil && a.Refusal == "" && utf8.ValidString(a.Feedback) && err == nil && verdict == "request_changes" &&
		a.FinalSHA256 == authority.Digest([]byte(a.Feedback))
}
