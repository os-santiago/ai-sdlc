package externalreview

import (
	"encoding/json"
	"errors"
	"regexp"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
)

// ErrCommand refuses an external repair derivation command or reference.
var ErrCommand = errors.New("external repair command denied")

var (
	roundID   = regexp.MustCompile(`^external-repair-[a-f0-9]{64}$`)
	workID    = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)
	commandID = regexp.MustCompile(`^external-repair-command-[a-f0-9]{64}$`)
)

// Reference binds one generation, and the publication of its repaired
// candidate, to one recorded repair round. It is an immutable evidence
// binding: it grants no budget, carries no review text and cannot widen the
// files a repair may change. The signed execution command carries it
// (execution.Command.ExternalReview) and so does the signed publication
// command of the repaired candidate (publication.Command.ExternalReview).
type Reference struct {
	// RoundID is the round's Lineage.ID().
	RoundID       string `json:"roundID"`
	PublicationID string `json:"publicationID"`
	Round         int    `json:"round"`
	// StartCandidateID is the captured candidate whose tree the round starts
	// from: the published candidate for round 1, the previous round's
	// repaired candidate afterwards. Its tree is the tree of ParentHeadSHA.
	StartCandidateID string `json:"startCandidateID"`
	// ParentHeadSHA is the pull request head the repaired commit must have
	// as its only parent; BaseSHA is the publication's unchanged base.
	ParentHeadSHA string `json:"parentHeadSHA"`
	BaseSHA       string `json:"baseSHA"`
	// FeedbackSHA256 binds the exact sanitized items of the round.
	FeedbackSHA256 string `json:"feedbackSHA256"`
	// StartTreeSHA256 and OriginalTreeSHA256 are workspace tree digests of
	// the start candidate and of the original source: the repaired delta stays
	// cumulative against the original source.
	StartTreeSHA256    string `json:"startTreeSHA256"`
	OriginalTreeSHA256 string `json:"originalTreeSHA256"`
	// DeadlineAt is the round's deadline (Unix milliseconds). No command
	// bound to the round may outlive it.
	DeadlineAt int64 `json:"deadlineAt"`
}

// Valid reports whether the reference is well formed.
func (r Reference) Valid() bool {
	return roundID.MatchString(r.RoundID) && publicationID.MatchString(r.PublicationID) && r.Round >= 1 && r.Round <= MaxRoundsLimit &&
		candidateID.MatchString(r.StartCandidateID) && sha1Hex.MatchString(r.ParentHeadSHA) && sha1Hex.MatchString(r.BaseSHA) && r.ParentHeadSHA != r.BaseSHA &&
		sha256Hex.MatchString(r.FeedbackSHA256) && sha256Hex.MatchString(r.StartTreeSHA256) && sha256Hex.MatchString(r.OriginalTreeSHA256) &&
		r.StartTreeSHA256 != r.OriginalTreeSHA256 && r.DeadlineAt > 0
}

// Binds reports whether r is the reference of the round l: same identity,
// publication, round, parent head, base, feedback and deadline. The round's
// published candidate is the start of round 1 only.
func (r Reference) Binds(l Lineage) bool {
	if !r.Valid() || !l.shape() || l.ID() != r.RoundID {
		return false
	}
	return r.PublicationID == l.PublicationID && r.Round == l.Round && r.ParentHeadSHA == l.ParentHeadSHA && r.BaseSHA == l.BaseSHA &&
		r.FeedbackSHA256 == l.FeedbackSHA256 && r.DeadlineAt == l.DeadlineAt && (l.Round != 1 || r.StartCandidateID == l.ParentCandidateID)
}

// CommandVersion is the version of the signed derivation command.
const CommandVersion = "ai-sdlc.external-repair-command/v1"

// Operation is the signed release-manager -> orchestrator operation that
// derives one recorded round into a generation.
const Operation = "repair-external-review"

// Command asks the orchestrator to derive the recorded round its reference
// names into one child generation. It conveys references only: the items stay
// in the round journal, and the orchestrator re-reads the round, the start
// candidate and its signed generation before it reserves anything.
type Command struct {
	Version           string    `json:"version"`
	Repository        string    `json:"repository"`
	WorkItemID        string    `json:"workItemID"`
	AuthorityRevision string    `json:"authorityRevision"`
	Reference         Reference `json:"reference"`
	ExpiresAt         int64     `json:"expiresAt"`
}

// ID is the command's stable identity.
func (c Command) ID() string {
	raw, _ := json.Marshal(c)
	return "external-repair-command-" + authority.Digest(raw)
}

// ValidCommandID reports whether id has the shape of a command identity.
func ValidCommandID(id string) bool { return commandID.MatchString(id) }

// VerifyCommand verifies a signed derivation command for the current policy.
// The command expires no later than the round's deadline and within an hour.
func VerifyCommand(p authority.Policy, receipt authority.Receipt, raw []byte, now time.Time) (Command, error) {
	var c Command
	if len(raw) < 1 || len(raw) > 16384 || authority.DecodeStrict(raw, &c) != nil || c.Version != CommandVersion ||
		!workID.MatchString(c.WorkItemID) || c.Repository != p.Repository || c.AuthorityRevision != p.Revision() ||
		!c.Reference.Valid() || receipt.ID != c.ID() || !time.UnixMilli(c.ExpiresAt).After(now) || c.ExpiresAt > c.Reference.DeadlineAt ||
		time.UnixMilli(c.ExpiresAt).After(now.Add(time.Hour)) || p.VerifyReceipt(receipt, "orchestrator", Operation, raw) != nil {
		return Command{}, ErrCommand
	}
	return c, nil
}
