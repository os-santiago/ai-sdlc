package externalreview

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
)

func referenceFixture(now time.Time) (Lineage, Reference) {
	l := Lineage{Version: LineageVersion, PublicationID: "publication-" + strings.Repeat("1", 64), ParentCandidateID: "execution-" + strings.Repeat("2", 64), Round: 1,
		BaseSHA: strings.Repeat("a", 40), ParentHeadSHA: strings.Repeat("c", 40), FeedbackSHA256: strings.Repeat("e", 64),
		StartedAt: now.UnixMilli(), DeadlineAt: now.Add(30 * time.Minute).UnixMilli()}
	return l, Reference{RoundID: l.ID(), PublicationID: l.PublicationID, Round: 1, StartCandidateID: l.ParentCandidateID, ParentHeadSHA: l.ParentHeadSHA,
		BaseSHA: l.BaseSHA, FeedbackSHA256: l.FeedbackSHA256, StartTreeSHA256: strings.Repeat("3", 64), OriginalTreeSHA256: strings.Repeat("4", 64), DeadlineAt: l.DeadlineAt}
}

func TestReferenceBindsExactlyItsRound(t *testing.T) {
	l, r := referenceFixture(time.Now())
	if !r.Valid() || !r.Binds(l) {
		t.Fatal("valid reference refused")
	}
	for name, mutate := range map[string]func(*Reference){
		"round-id":      func(r *Reference) { r.RoundID = "external-repair-" + strings.Repeat("9", 64) },
		"publication":   func(r *Reference) { r.PublicationID = "publication-" + strings.Repeat("8", 64) },
		"round":         func(r *Reference) { r.Round = 2 },
		"start":         func(r *Reference) { r.StartCandidateID = "execution-" + strings.Repeat("7", 64) },
		"parent":        func(r *Reference) { r.ParentHeadSHA = strings.Repeat("d", 40) },
		"base":          func(r *Reference) { r.BaseSHA = strings.Repeat("b", 40) },
		"feedback":      func(r *Reference) { r.FeedbackSHA256 = strings.Repeat("f", 64) },
		"deadline":      func(r *Reference) { r.DeadlineAt++ },
		"same-trees":    func(r *Reference) { r.StartTreeSHA256 = r.OriginalTreeSHA256 },
		"base-is-head":  func(r *Reference) { r.BaseSHA = r.ParentHeadSHA },
		"no-deadline":   func(r *Reference) { r.DeadlineAt = 0 },
		"bad-round-max": func(r *Reference) { r.Round = MaxRoundsLimit + 1 },
	} {
		changed := r
		mutate(&changed)
		if changed.Binds(l) {
			t.Fatal("reference bound a different round", name)
		}
	}
	// A later round's start is the previous round's candidate, not the
	// published one.
	l.Round, l.ParentHeadSHA = 2, strings.Repeat("d", 40)
	r.RoundID, r.Round, r.ParentHeadSHA, r.StartCandidateID = l.ID(), 2, l.ParentHeadSHA, "execution-"+strings.Repeat("6", 64)
	if !r.Binds(l) {
		t.Fatal("later round refused")
	}
}

func commandFixture(t *testing.T) (authority.BootstrapMaterial, Command, time.Time) {
	t.Helper()
	m, err := authority.Bootstrap("os-santiago/homedir", "ai-sdlc-production")
	if err != nil {
		t.Fatal(err)
	}
	m.Policy.Autonomy, m.Policy.Freeze = "auto-merge-low", false
	now := time.Now()
	_, r := referenceFixture(now)
	return m, Command{Version: CommandVersion, Repository: m.Policy.Repository, WorkItemID: "11111111-1111-4111-8111-111111111111",
		AuthorityRevision: m.Policy.Revision(), Reference: r, ExpiresAt: now.Add(10 * time.Minute).UnixMilli()}, now
}

func TestDerivationCommandRequiresTheReleaseManagerAndTheRoundDeadline(t *testing.T) {
	m, c, now := commandFixture(t)
	raw, _ := json.Marshal(c)
	signed, err := m.Identities["release-manager"].Seal(m.Policy, c.ID(), Operation, raw)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = VerifyCommand(m.Policy, signed, raw, now); err != nil || !ValidCommandID(c.ID()) {
		t.Fatal("valid command refused", err)
	}
	for _, role := range []string{"verifier", "worker", "orchestrator"} {
		if _, e := m.Identities[role].Seal(m.Policy, c.ID(), Operation, raw); e == nil {
			t.Fatal("unauthorized signer", role)
		}
	}
	low := m.Policy
	low.Autonomy = "auto-pr"
	if _, err = VerifyCommand(low, signed, raw, now); err == nil {
		t.Fatal("derivation below the merge ceiling")
	}
	for name, mutate := range map[string]func(*Command){
		"version":    func(c *Command) { c.Version = "v0" },
		"repository": func(c *Command) { c.Repository = "other/repository" },
		"work":       func(c *Command) { c.WorkItemID = "x" },
		"revision":   func(c *Command) { c.AuthorityRevision = strings.Repeat("0", 64) },
		"reference":  func(c *Command) { c.Reference.Round = 0 },
		"expired":    func(c *Command) { c.ExpiresAt = now.Add(-time.Second).UnixMilli() },
		"past-round": func(c *Command) { c.ExpiresAt = c.Reference.DeadlineAt + 1 },
		"too-long": func(c *Command) {
			c.Reference.DeadlineAt = now.Add(2 * time.Hour).UnixMilli()
			c.ExpiresAt = now.Add(61 * time.Minute).UnixMilli()
		},
	} {
		changed := c
		mutate(&changed)
		raw, _ := json.Marshal(changed)
		signed, err := m.Identities["release-manager"].Seal(m.Policy, changed.ID(), Operation, raw)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = VerifyCommand(m.Policy, signed, raw, now); err == nil {
			t.Fatal("invalid command accepted", name)
		}
	}
}

func TestItemsRoundTripOnlyInCanonicalForm(t *testing.T) {
	items := []Item{{Thread: "PRRT_a", Path: "src/A.java", Line: 3, Text: "x < y"}}
	raw, err := EncodeItems(items)
	if err != nil {
		t.Fatal(err)
	}
	back, err := DecodeItems(raw)
	digest, _ := FeedbackDigest(items)
	if err != nil || len(back) != 1 || back[0] != items[0] || authority.Digest(raw) != digest {
		t.Fatal("round trip", err)
	}
	for _, bad := range []string{`[]`, ` [{"thread":"PRRT_a","path":"src/A.java","line":3,"text":"x < y"}]`, `[{"thread":"PRRT_a","path":"src/A.java","line":3,"text":"x < y"}]`} {
		if _, err := DecodeItems([]byte(bad)); err == nil {
			t.Fatal("non-canonical items accepted", bad)
		}
	}
}
