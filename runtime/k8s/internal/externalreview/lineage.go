package externalreview

import (
	"encoding/json"
	"errors"
	"regexp"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
)

// LineageVersion is the version of a repair round record.
const LineageVersion = "ai-sdlc.external-repair/v1"

var (
	ErrBudget  = errors.New("external repair budget exhausted or invalid")
	ErrLineage = errors.New("external repair lineage invalid")
)

var (
	publicationID = regexp.MustCompile(`^publication-[a-f0-9]{64}$`)
	candidateID   = regexp.MustCompile(`^execution-[a-f0-9]{64}$`)
	sha1Hex       = regexp.MustCompile(`^[a-f0-9]{40}$`)
	sha256Hex     = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

// Lineage is one repair round of a published pull request. Rounds of one
// publication form a chain: round 1's parent is the published head; each
// later round's parent is the previous round's pushed result. The base never
// changes, so every round's delta is cumulative against the original source.
type Lineage struct {
	Version       string `json:"version"`
	PublicationID string `json:"publicationID"`
	// ParentCandidateID is the published candidate the first round repairs.
	ParentCandidateID string `json:"parentCandidateID"`
	Round             int    `json:"round"`
	BaseSHA           string `json:"baseSHA"`
	ParentHeadSHA     string `json:"parentHeadSHA"`
	// FeedbackSHA256 binds the round to its exact fenced items.
	FeedbackSHA256 string `json:"feedbackSHA256"`
	StartedAt      int64  `json:"startedAt"`
	DeadlineAt     int64  `json:"deadlineAt"`
	// ResultHeadSHA is the fast-forward commit the round pushed; empty until
	// the repaired candidate passed verification and independent review and
	// was pushed.
	ResultHeadSHA string `json:"resultHeadSHA,omitempty"`
}

// ID is the round's stable identity.
func (l Lineage) ID() string {
	l.ResultHeadSHA = ""
	raw, _ := json.Marshal(l)
	return "external-repair-" + authority.Digest(raw)
}

func (l Lineage) shape() bool {
	return l.Version == LineageVersion && publicationID.MatchString(l.PublicationID) && candidateID.MatchString(l.ParentCandidateID) &&
		l.Round >= 1 && l.Round <= MaxRoundsLimit && sha1Hex.MatchString(l.BaseSHA) && sha1Hex.MatchString(l.ParentHeadSHA) && l.ParentHeadSHA != l.BaseSHA &&
		sha256Hex.MatchString(l.FeedbackSHA256) && l.StartedAt > 0 && l.DeadlineAt > l.StartedAt &&
		(l.ResultHeadSHA == "" || (sha1Hex.MatchString(l.ResultHeadSHA) && l.ResultHeadSHA != l.ParentHeadSHA && l.ResultHeadSHA != l.BaseSHA))
}

// FeedbackDigest is the digest a round binds for its items.
func FeedbackDigest(items []Item) (string, error) {
	raw, e := encode(items)
	if e != nil {
		return "", e
	}
	return authority.Digest(raw), nil
}

// Authorize decides whether next may start, given the publication's earlier
// rounds (in order) and the published head. It enforces:
//   - the policy is enabled and valid;
//   - budget: next is round len(prior)+1 and at most MaxRounds, every prior
//     round finished (pushed) and none is still open;
//   - lineage: one publication and candidate, an unchanged base, and a
//     parent head equal to the published head (round 1) or the previous
//     round's result;
//   - no repeated feedback: a round never retries the same items;
//   - time: the round's deadline is at most DeadlineSeconds after its start,
//     and it starts before that deadline.
func Authorize(c Config, published string, prior []Lineage, next Lineage, now time.Time) error {
	if !c.Valid() || !c.Enabled {
		return ErrBudget
	}
	return AuthorizeChain(c.MaxRounds, c.DeadlineSeconds, published, prior, next, now)
}

// AuthorizeChain is Authorize's budget, lineage, feedback and time rule for
// a round under a reviewed round bound (maxRounds, at most MaxRoundsLimit)
// and deadline bound (deadlineSeconds), without the external review policy:
// CI-failure repair (cifailureflow) shares the publication's lineage and
// applies the same rule with its own policy.
func AuthorizeChain(maxRounds, deadlineSeconds int, published string, prior []Lineage, next Lineage, now time.Time) error {
	if maxRounds < 1 || maxRounds > MaxRoundsLimit || deadlineSeconds < MinDeadlineSeconds || deadlineSeconds > MaxDeadlineSeconds {
		return ErrBudget
	}
	if !next.shape() || next.ResultHeadSHA != "" || !sha1Hex.MatchString(published) {
		return ErrLineage
	}
	if next.Round != len(prior)+1 || next.Round > maxRounds {
		return ErrBudget
	}
	if next.DeadlineAt-next.StartedAt > int64(deadlineSeconds)*1000 || now.UnixMilli() < next.StartedAt || now.UnixMilli() >= next.DeadlineAt {
		return ErrBudget
	}
	parent := published
	for i, p := range prior {
		if !p.shape() || p.Round != i+1 || p.PublicationID != next.PublicationID || p.ParentCandidateID != next.ParentCandidateID || p.BaseSHA != next.BaseSHA || p.ParentHeadSHA != parent {
			return ErrLineage
		}
		if p.ResultHeadSHA == "" {
			// An open or failed round ends the budget: it is never retried.
			return ErrBudget
		}
		if p.FeedbackSHA256 == next.FeedbackSHA256 {
			return ErrLineage
		}
		parent = p.ResultHeadSHA
	}
	if next.ParentHeadSHA != parent {
		return ErrLineage
	}
	return nil
}

// Assignment is the generator context of one repair round: its lineage and
// the sanitized items. It carries no raw review text.
type Assignment struct {
	Lineage Lineage `json:"lineage"`
	Items   []Item  `json:"items"`
}

// Valid reports whether the round is well formed and its items are exactly
// the ones its lineage binds. The items are exactly one kind (ItemsKind):
// forge review threads or CI-failure check evidence, never a mix.
func (a Assignment) Valid() bool {
	if !a.Lineage.shape() || a.Lineage.ResultHeadSHA != "" || ItemsKind(a.Items) == "" {
		return false
	}
	for _, it := range a.Items {
		if it.Line < 0 || it.Text == "" || len(it.Text) > MaxCommentBytes {
			return false
		}
	}
	digest, e := FeedbackDigest(a.Items)
	return e == nil && digest == a.Lineage.FeedbackSHA256
}
