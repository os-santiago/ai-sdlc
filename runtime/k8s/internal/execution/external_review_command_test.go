package execution

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repair"
)

func externalCommandFixture(t *testing.T) (authority.BootstrapMaterial, Command, time.Time) {
	t.Helper()
	m, err := authority.Bootstrap("os-santiago/homedir", "ai-sdlc-production")
	if err != nil {
		t.Fatal(err)
	}
	m.Policy.Autonomy, m.Policy.Freeze = "auto-pr", false
	now := time.Now()
	c := Command{Version: Version, WorkItemID: "11111111-1111-4111-8111-111111111111", Attempt: 2, Repository: m.Policy.Repository, IssueNumber: 3, Generation: 1,
		AdmissionID: "admission-issue-" + strings.Repeat("a", 64), SourceSHA: strings.Repeat("a", 40), ProfileSHA256: strings.Repeat("b", 64),
		AuthorityRevision: m.Policy.Revision(), ExpiresAt: now.Add(20 * time.Minute).UnixMilli(),
		ExternalReview: &externalreview.Reference{RoundID: "external-repair-" + strings.Repeat("1", 64), PublicationID: "publication-" + strings.Repeat("2", 64), Round: 1,
			StartCandidateID: "execution-" + strings.Repeat("3", 64), ParentHeadSHA: strings.Repeat("c", 40), BaseSHA: strings.Repeat("a", 40),
			FeedbackSHA256: strings.Repeat("e", 64), StartTreeSHA256: strings.Repeat("4", 64), OriginalTreeSHA256: strings.Repeat("5", 64), DeadlineAt: now.Add(30 * time.Minute).UnixMilli()}}
	return m, c, now
}

func signedExecution(t *testing.T, m authority.BootstrapMaterial, c Command, now time.Time) error {
	t.Helper()
	raw, _ := json.Marshal(c)
	receipt, err := m.Identities["orchestrator"].Seal(m.Policy, c.ID(), "execute-work", raw)
	if err != nil {
		t.Fatal(err)
	}
	_, err = Verify(m.Policy, receipt, raw, now)
	return err
}

// An external review child is bound to its round: never a review repair,
// attempts 2 to 5, and never past the round's deadline. Commands without the
// reference keep their bytes, so their IDs are unchanged.
func TestExecutionCommandExternalReviewBounds(t *testing.T) {
	m, c, now := externalCommandFixture(t)
	if err := signedExecution(t, m, c, now); err != nil {
		t.Fatal("valid external child refused", err)
	}
	for attempt := 2; attempt <= MaxExternalReviewAttempt; attempt++ {
		changed := c
		changed.Attempt = attempt
		if signedExecution(t, m, changed, now) != nil {
			t.Fatal("attempt refused", attempt)
		}
	}
	reference := *c.ExternalReview
	for name, mutate := range map[string]func(*Command){
		"attempt-1":      func(c *Command) { c.Attempt = 1 },
		"attempt-6":      func(c *Command) { c.Attempt = MaxExternalReviewAttempt + 1 },
		"with-repair":    func(c *Command) { c.Repair = &repair.Reference{} },
		"invalid-ref":    func(c *Command) { r := reference; r.Round = 0; c.ExternalReview = &r },
		"past-deadline":  func(c *Command) { r := reference; r.DeadlineAt = c.ExpiresAt - 1; c.ExternalReview = &r },
	} {
		changed := c
		mutate(&changed)
		if signedExecution(t, m, changed, now) == nil {
			t.Fatal("invalid external child accepted", name)
		}
	}
	plain := c
	plain.ExternalReview, plain.Attempt = nil, 1
	raw, _ := json.Marshal(plain)
	if bytes.Contains(raw, []byte("externalReview")) || signedExecution(t, m, plain, now) != nil {
		t.Fatal("a command without a round changed shape")
	}
}
