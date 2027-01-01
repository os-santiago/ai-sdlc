package bootstrap

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
)

// The candidate authority ceiling admits a repair-external-review grant only
// when the installation enables external review repair
// (AI_SDLC_EXTERNAL_REVIEW, on top of verification, review, publication and
// merge); with the flag off, the same policy is refused.
func TestCandidateCeilingAdmitsExternalReviewOnlyWithItsFlag(t *testing.T) {
	t.Setenv("AI_SDLC_RUNTIME_MODE", "verification")
	t.Setenv("AI_SDLC_INDEPENDENT_REVIEW", "true")
	t.Setenv("AI_SDLC_PUBLICATION", "true")
	t.Setenv("AI_SDLC_MERGE", "true")
	c, m := files(t)
	m.Policy.Repository = "os-santiago/homedir"
	m.Policy.Autonomy = "auto-merge-low"
	var grants []authority.Grant
	for _, g := range m.Policy.Grants {
		switch g.Operation {
		case "admit-issue", "plan-admission", "execute-work", "verify-artifact", "publish-candidate", "merge-publication", "repair-external-review":
			grants = append(grants, g)
		}
	}
	external := false
	for _, g := range grants {
		external = external || g.Operation == "repair-external-review"
	}
	if !external {
		t.Fatal("fixture policy has no repair-external-review grant")
	}
	m.Policy.Grants = grants
	raw, _ := json.Marshal(m.Policy)
	if os.WriteFile(c.PolicyPath, raw, 0600) != nil {
		t.Fatal("policy")
	}
	for _, value := range []string{"", "false", "unexpected"} {
		t.Setenv("AI_SDLC_EXTERNAL_REVIEW", value)
		if _, _, e := c.Authority(); e == nil || ExternalReviewEnabled() {
			t.Fatalf("repair-external-review admitted with AI_SDLC_EXTERNAL_REVIEW=%q", value)
		}
	}
	t.Setenv("AI_SDLC_EXTERNAL_REVIEW", "true")
	if _, _, e := c.Authority(); e != nil || !ExternalReviewEnabled() {
		t.Fatal("enabled external review repair refused", e)
	}
}
