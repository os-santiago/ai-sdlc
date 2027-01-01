package verificationflow

import (
	"bytes"
	"encoding/json"
	"regexp"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/failuresummary"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/podtransport"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repair"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repositorytests"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/verification"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// FailureRecordVersion names the recorded verification failure record
// whose summary carries no message, FailureRecordMessagesVersion the record
// whose summary carries at least one compiler message and no test failure
// message, and FailureRecordTestMessagesVersion the record whose summary
// carries at least one test failure message (issue 1019). A verifier writes
// the lowest version that holds the summary, so a record stays readable by
// an orchestrator that predates what it does not carry; a record with a
// message its version does not admit is refused, so a reader never takes
// prose from a record that claims none.
//
// FailureRecordAnalysisVersion names the record of a "candidate-analysis"
// refusal, whose summary lists failed analysis commands and nothing else
// (issue #1872); an orchestrator that predates it refuses it, so it derives
// no repair from it.
const (
	FailureRecordVersion             = "ai-sdlc.verification-failure/v1"
	FailureRecordMessagesVersion     = "ai-sdlc.verification-failure/v2"
	FailureRecordTestMessagesVersion = "ai-sdlc.verification-failure/v3"
	FailureRecordAnalysisVersion     = "ai-sdlc.verification-failure/v4"
)

// failureRecordVersion is the version a record of summary s is written with.
func failureRecordVersion(s repositorytests.FailureSummary) string {
	if failuresummary.HasAnalysis(s) {
		return FailureRecordAnalysisVersion
	}
	if failuresummary.HasTestMessages(s) {
		return FailureRecordTestMessagesVersion
	}
	if failuresummary.HasMessages(s) {
		return FailureRecordMessagesVersion
	}
	return FailureRecordVersion
}

// FailureRecord is the bounded, structured detail of a "candidate-failed"
// refusal that an installation enabling verification failure summaries
// records with the refusal (docs/operations/verification-failure-summary.md).
// It binds the summary to the signed verification command (its ID and
// payload digest), the candidate tree the runs used and the digest of the
// candidate result lines the summary was read from. The summary holds test
// names with their bounded failure messages, and compiler error locations
// with their bounded compiler messages only: untrusted repository data,
// bounded and charset-restricted, never other output. It is never logged and
// never evidence.
type FailureRecord struct {
	Version               string                         `json:"version"`
	VerificationID        string                         `json:"verificationId"`
	PayloadDigest         string                         `json:"payloadDigest"`
	Reason                string                         `json:"reason"`
	CandidateTreeSHA256   string                         `json:"candidateTreeSHA256"`
	CandidateResultSHA256 string                         `json:"candidateResultSHA256"`
	Summary               repositorytests.FailureSummary `json:"summary"`
}

// encodeFailureRecord renders a record after checking it, within
// store.MaxVerificationFailureBytes.
func encodeFailureRecord(r FailureRecord) ([]byte, error) {
	if !r.valid() {
		return nil, repositorytests.ErrResult
	}
	// HTML escaping off, as for result lines: a compiler message's '<' and
	// '>' take one byte each, and failuresummary.MaxEncodedBytes already
	// bounds the escaped form.
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if encoder.Encode(r) != nil {
		return nil, repositorytests.ErrResult
	}
	raw := bytes.TrimSuffix(out.Bytes(), []byte("\n"))
	if len(raw) > store.MaxVerificationFailureBytes {
		return nil, repositorytests.ErrResult
	}
	return raw, nil
}

var verificationIDPattern = regexp.MustCompile(`^verification-[a-f0-9]{64}$`)

// ParseFailureRecord accepts exactly one bounded record for the verification
// id and payload digest a consumer already authenticated.
func ParseFailureRecord(raw []byte, id, payloadDigest string) (FailureRecord, error) {
	var r FailureRecord
	if len(raw) == 0 || len(raw) > store.MaxVerificationFailureBytes || authority.DecodeStrict(raw, &r) != nil || !r.valid() || r.VerificationID != id || r.PayloadDigest != payloadDigest {
		return FailureRecord{}, repositorytests.ErrResult
	}
	return r, nil
}

// valid admits a "candidate-failed" record without analysis failures, a
// "candidate-analysis" record whose summary lists only analysis failures
// (issue #1872), or a fixed-feedback record ("no-test-change",
// "no-failing-test", a publication scope or module mismatch refusal) whose
// summary is exactly empty: its repair feedback is fixed text, so nothing
// candidate-derived is recorded (repair.SummaryShape).
func (r FailureRecord) valid() bool {
	reason := repair.SummaryShape(r.Reason, r.Summary)
	return r.Version == failureRecordVersion(r.Summary) && verificationIDPattern.MatchString(r.VerificationID) && workspacebundle.ValidDigest(r.PayloadDigest) &&
		reason && workspacebundle.ValidDigest(r.CandidateTreeSHA256) && workspacebundle.ValidDigest(r.CandidateResultSHA256) &&
		repositorytests.ValidFailureSummary(r.Summary)
}

// testsPod is one repository-tests run's pod plan. Summarize reaches it only
// from the installation option; the pod plan keeps the argument to the
// candidate run (repositorytests.Summarizes).
func testsPod(c verification.Command, run, tree string, v project.Verification, cache, overlay, mailboxImage, runtimeClass string, summarize bool) repositorytests.Pod {
	if run != repositorytests.RunCandidate {
		// Only the candidate tree carries the updated versions.
		overlay = ""
	}
	return repositorytests.Pod{Namespace: podtransport.VerifierNamespace, MailboxImage: mailboxImage, RuntimeClass: runtimeClass, VerificationID: c.ID(), WorkItemID: c.WorkItemID,
		Run: run, SourceSHA: c.SourceSHA, TreeSHA256: tree, Verification: v, DependencyCache: cache, DependencyOverlay: overlay, Summarize: summarize}
}

// failureToRecord is the record a stopping verification writes with its
// refusal: only with the installation option, only for a refusal recorded
// under the live claim ("comparison-failed"), and only when the decision
// kept a summary. A missing-tests refusal (its summary is empty) and a
// candidate-analysis refusal (issue #1872) are recorded only with repairable
// (verification repair enabled), where they are what the repair handoff
// queues from. Anything else, or a record that does not
// encode, records none.
func failureToRecord(summarize, repairable bool, reason string, refused DecisionError, id, payloadDigest, candidateTree string) ([]byte, bool) {
	if !summarize || reason != "comparison-failed" || refused.Failure == nil ||
		((repair.FixedFeedbackRefusal(refused.Reason) || refused.Reason == repair.AnalysisRefusal) && !repairable) {
		return nil, false
	}
	record, err := encodeFailureRecord(FailureRecord{Version: failureRecordVersion(*refused.Failure), VerificationID: id, PayloadDigest: payloadDigest,
		Reason: refused.Reason, CandidateTreeSHA256: candidateTree, CandidateResultSHA256: refused.CandidateResultSHA256, Summary: *refused.Failure})
	return record, err == nil
}
