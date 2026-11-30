package verificationflow

import (
	"bytes"
	"encoding/json"
	"regexp"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repositorytests"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// FailureRecordVersion names the recorded verification failure record.
const FailureRecordVersion = "ai-sdlc.verification-failure/v1"

// FailureRecord is the bounded, structured detail of a "candidate-failed"
// refusal that an installation enabling verification failure summaries
// records with the refusal (docs/operations/verification-failure-summary.md).
// It binds the summary to the signed verification command (its ID and
// payload digest), the candidate tree the runs used and the digest of the
// candidate result lines the summary was read from. The summary holds test
// names and compiler error locations only: untrusted repository data,
// bounded and charset-restricted, never messages or output. It is never
// logged and never evidence.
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
	// HTML escaping off, as for result lines (the summary charset admits
	// no '<', '>' or '&' anyway).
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

func (r FailureRecord) valid() bool {
	return r.Version == FailureRecordVersion && verificationIDPattern.MatchString(r.VerificationID) && workspacebundle.ValidDigest(r.PayloadDigest) &&
		r.Reason == store.VerificationFailureReason && workspacebundle.ValidDigest(r.CandidateTreeSHA256) && workspacebundle.ValidDigest(r.CandidateResultSHA256) &&
		repositorytests.ValidFailureSummary(r.Summary)
}
