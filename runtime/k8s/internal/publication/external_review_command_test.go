package publication

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
)

// A republication command binds a valid round reference on the same base,
// started from another candidate and expiring by the round's deadline. A
// command without one keeps its bytes.
func TestPublicationCommandExternalReviewBinding(t *testing.T) {
	m, c, _, now := fixture(t)
	verify := func(c Command) error {
		raw, _ := json.Marshal(c)
		receipt, err := m.Identities["verifier"].Seal(m.Policy, c.ID(), "publish-candidate", raw)
		if err != nil {
			t.Fatal(err)
		}
		_, err = Verify(m.Policy, receipt, raw, now)
		return err
	}
	plain, _ := json.Marshal(c)
	if bytes.Contains(plain, []byte("externalReview")) {
		t.Fatal("plain publication changed shape")
	}
	ref := externalreview.Reference{RoundID: "external-repair-" + strings.Repeat("1", 64), PublicationID: "publication-" + strings.Repeat("2", 64), Round: 1,
		StartCandidateID: "execution-" + strings.Repeat("3", 64), ParentHeadSHA: strings.Repeat("c", 40), BaseSHA: c.SourceSHA,
		FeedbackSHA256: strings.Repeat("e", 64), StartTreeSHA256: strings.Repeat("4", 64), OriginalTreeSHA256: strings.Repeat("5", 64), DeadlineAt: c.ExpiresAt}
	bound := c
	bound.ExternalReview = &ref
	if err := verify(bound); err != nil {
		t.Fatal("valid republication refused", err)
	}
	for name, mutate := range map[string]func(*externalreview.Reference){
		"invalid":       func(r *externalreview.Reference) { r.Round = 0 },
		"same-start":    func(r *externalreview.Reference) { r.StartCandidateID = c.CandidateID },
		"other-base":    func(r *externalreview.Reference) { r.BaseSHA = strings.Repeat("d", 40) },
		"past-deadline": func(r *externalreview.Reference) { r.DeadlineAt = c.ExpiresAt - 1 },
	} {
		r := ref
		mutate(&r)
		changed := c
		changed.ExternalReview = &r
		if verify(changed) == nil {
			t.Fatal("invalid republication accepted", name)
		}
	}
}
