package repair

import (
	"encoding/json"
	"errors"
	"regexp"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
)

const Version = "ai-sdlc.repair-command/v1"

// VerificationVersion is the references-only command a verifier sends to
// derive one repair from a "candidate-failed" verification refusal. It
// shares Command's shape and the "repair-candidate" operation with review
// repair (the same verifier-to-orchestrator authority edge); the version
// selects the evidence the orchestrator checks.
const VerificationVersion = "ai-sdlc.verification-repair-command/v1"

var ErrRepair = errors.New("repair authority denied")
var workID = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)

// Command conveys references only. Review prose stays in the private ledger;
// neither the reviewer nor this command can allocate fresh generation budget.
type Command struct {
	Version           string    `json:"version"`
	Repository        string    `json:"repository"`
	WorkItemID        string    `json:"workItemID"`
	AuthorityRevision string    `json:"authorityRevision"`
	Reference         Reference `json:"reference"`
	ExpiresAt         int64     `json:"expiresAt"`
}

func (c Command) ID() string {
	raw, _ := json.Marshal(c)
	return "repair-" + authority.Digest(raw)
}

// Verify accepts only a review repair command.
func Verify(p authority.Policy, receipt authority.Receipt, raw []byte, now time.Time) (Command, error) {
	return verify(p, receipt, raw, now, Version)
}

// VerifyVerification accepts only a verification repair command.
func VerifyVerification(p authority.Policy, receipt authority.Receipt, raw []byte, now time.Time) (Command, error) {
	return verify(p, receipt, raw, now, VerificationVersion)
}

// CommandVersion returns a command's version without authenticating it, so
// the shared inbox can route it to the matching verification. It authorizes
// nothing: each route verifies the whole command.
func CommandVersion(raw []byte) string {
	var head struct {
		Version string `json:"version"`
	}
	if len(raw) < 1 || len(raw) > 16384 || json.Unmarshal(raw, &head) != nil {
		return ""
	}
	return head.Version
}

func verify(p authority.Policy, receipt authority.Receipt, raw []byte, now time.Time, version string) (Command, error) {
	var c Command
	if len(raw) < 1 || len(raw) > 16384 || authority.DecodeStrict(raw, &c) != nil || c.Version != version ||
		c.Reference.Verification() != (version == VerificationVersion) ||
		!workID.MatchString(c.WorkItemID) || c.Repository != p.Repository || c.AuthorityRevision != p.Revision() ||
		!c.Reference.Valid() || receipt.ID != c.ID() || !time.UnixMilli(c.ExpiresAt).After(now) ||
		time.UnixMilli(c.ExpiresAt).After(now.Add(time.Hour)) || p.VerifyReceipt(receipt, "orchestrator", "repair-candidate", raw) != nil {
		return Command{}, ErrRepair
	}
	return c, nil
}
