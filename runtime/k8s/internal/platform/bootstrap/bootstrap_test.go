package bootstrap

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

func files(t *testing.T) (*Component, authority.BootstrapMaterial) {
	t.Helper()
	material, err := authority.Bootstrap("example/project", "production-test")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	c := &Component{Name: "worker", PolicyPath: filepath.Join(dir, "policy.json"), IdentityPath: filepath.Join(dir, "identity.json")}
	policy, _ := json.Marshal(material.Policy)
	identity, _ := json.Marshal(material.Identities["worker"])
	if err := os.WriteFile(c.PolicyPath, policy, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(c.IdentityPath, identity, 0600); err != nil {
		t.Fatal(err)
	}
	return c, material
}

func TestMountedAuthorityRejectsMissingWrongAndChangedIdentity(t *testing.T) {
	c, material := files(t)
	if _, _, err := c.Authority(); err != nil {
		t.Fatal(err)
	}
	wrong, _ := json.Marshal(material.Identities["relay"])
	if err := os.WriteFile(c.IdentityPath, wrong, 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Authority(); err == nil {
		t.Fatal("wrong component Secret accepted")
	}
	if err := os.Remove(c.IdentityPath); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Authority(); err == nil {
		t.Fatal("missing Secret accepted")
	}
	if err := os.WriteFile(c.IdentityPath, []byte(strings.Repeat(" ", 128*1024+1)), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Authority(); err == nil {
		t.Fatal("unbounded configuration accepted")
	}
}

func TestUnknownModesFailBeforeOpeningDatabase(t *testing.T) {
	for _, mode := range []string{"active", "observe", "typo"} {
		t.Setenv("AI_SDLC_RUNTIME_MODE", mode)
		if _, err := Open(context.Background(), "worker"); err == nil {
			t.Fatalf("unsupported mode %s started", mode)
		}
	}
	t.Setenv("AI_SDLC_RUNTIME_MODE", "")
	t.Setenv("DATABASE_URL", "")
	if _, err := Open(context.Background(), "worker"); err == nil {
		t.Fatal("missing store became a stateless service")
	}
}

func TestDedicatedStartupAndReadiness(t *testing.T) {
	databaseURL := os.Getenv("AI_SDLC_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("PostgreSQL required")
	}
	ctx := context.Background()
	admin, err := store.Open(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	if err := admin.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	passwords := map[string]string{}
	for _, role := range []string{"intake", "admission-controller", "orchestrator", "worker", "verifier", "release-manager", "relay", "deployer", "build-controller"} {
		passwords[role] = strings.ReplaceAll(role, "-", "_") + strings.Repeat("x", 40)
	}
	if err := admin.ProvisionRoles(ctx, passwords); err != nil {
		t.Fatal(err)
	}
	c, _ := files(t)
	t.Setenv("AI_SDLC_RUNTIME_MODE", "maintenance")
	t.Setenv("AI_SDLC_AUTHORITY_POLICY_PATH", c.PolicyPath)
	t.Setenv("AI_SDLC_IDENTITY_PATH", c.IdentityPath)
	t.Setenv("DATABASE_URL", databaseURL)
	if _, err := Open(ctx, "worker"); err == nil {
		t.Fatal("bootstrap database credential accepted")
	}
	u, err := url.Parse(databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword("aisdlc_worker", passwords["worker"])
	t.Setenv("DATABASE_URL", u.String())
	component, err := Open(ctx, "worker")
	if err != nil {
		t.Fatal(err)
	}
	defer component.DB.Close()
	if err := component.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := component.DB.Pool.ExecContext(ctx, `CREATE TABLE forbidden_service_schema_change(id integer)`); err == nil {
		t.Fatal("service role could perform schema setup")
	}
	if err := os.Remove(c.PolicyPath); err != nil {
		t.Fatal(err)
	}
	if err := component.Ready(ctx); err == nil {
		t.Fatal("readiness ignored revoked policy mount")
	}
}

func TestCandidateCeilingCannotGrantPublication(t *testing.T) {
	t.Setenv("AI_SDLC_RUNTIME_MODE", "candidate")
	c, m := files(t)
	m.Policy.Autonomy = "auto-pr"
	write := func() {
		b, _ := json.Marshal(m.Policy)
		if e := os.WriteFile(c.PolicyPath, b, 0600); e != nil {
			t.Fatal(e)
		}
	}
	write()
	if _, _, e := c.Authority(); e == nil {
		t.Fatal("candidate accepted downstream grants")
	}
	var grants []authority.Grant
	for _, g := range m.Policy.Grants {
		if g.Operation == "admit-issue" || g.Operation == "plan-admission" || g.Operation == "execute-work" {
			grants = append(grants, g)
		}
	}
	m.Policy.Grants = grants
	write()
	if _, _, e := c.Authority(); e != nil {
		t.Fatal(e)
	}
	m.Policy.Autonomy = "auto-deploy"
	write()
	if _, _, e := c.Authority(); e == nil {
		t.Fatal("candidate accepted deploy ceiling")
	}
}

func TestVerificationCeilingRejectsPublicationAndCandidateDowngrade(t *testing.T) {
	t.Setenv("AI_SDLC_RUNTIME_MODE", "verification")
	c, m := files(t)
	m.Policy.Autonomy = "auto-pr"
	var grants []authority.Grant
	for _, g := range m.Policy.Grants {
		if g.Operation == "admit-issue" || g.Operation == "plan-admission" || g.Operation == "execute-work" || g.Operation == "verify-artifact" {
			grants = append(grants, g)
		}
	}
	all := m.Policy.Grants
	m.Policy.Grants = grants
	write := func() {
		b, _ := json.Marshal(m.Policy)
		if os.WriteFile(c.PolicyPath, b, 0600) != nil {
			t.Fatal("policy")
		}
	}
	write()
	if _, _, err := c.Authority(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AI_SDLC_RUNTIME_MODE", "candidate")
	if _, _, err := c.Authority(); err == nil {
		t.Fatal("candidate accepted verification")
	}
	t.Setenv("AI_SDLC_RUNTIME_MODE", "verification")
	m.Policy.Grants = all
	write()
	if _, _, err := c.Authority(); err == nil {
		t.Fatal("verification accepted publication grants")
	}
}

func TestExplicitPublicationCeilingStillRejectsMergeAndDeploy(t *testing.T) {
	t.Setenv("AI_SDLC_RUNTIME_MODE", "verification")
	t.Setenv("AI_SDLC_INDEPENDENT_REVIEW", "true")
	t.Setenv("AI_SDLC_PUBLICATION", "true")
	c, m := files(t)
	m.Policy.Autonomy = "auto-pr"
	var grants []authority.Grant
	for _, g := range m.Policy.Grants {
		if g.Operation == "admit-issue" || g.Operation == "plan-admission" || g.Operation == "execute-work" || g.Operation == "verify-artifact" || g.Operation == "publish-candidate" {
			grants = append(grants, g)
		}
	}
	all := m.Policy.Grants
	m.Policy.Grants = grants
	write := func() {
		raw, _ := json.Marshal(m.Policy)
		if os.WriteFile(c.PolicyPath, raw, 0600) != nil {
			t.Fatal("policy fixture")
		}
	}
	write()
	if _, _, e := c.Authority(); e != nil || !PublicationEnabled() {
		t.Fatal("explicit publication ceiling rejected", e)
	}
	for _, change := range []struct{ name, value string }{{"AI_SDLC_RUNTIME_MODE", "candidate"}, {"AI_SDLC_RUNTIME_MODE", "maintenance"}, {"AI_SDLC_INDEPENDENT_REVIEW", "false"}, {"AI_SDLC_PUBLICATION", "false"}, {"AI_SDLC_PUBLICATION", "unexpected"}} {
		t.Run(change.name+change.value, func(t *testing.T) {
			t.Setenv(change.name, change.value)
			if _, _, e := c.Authority(); e == nil || PublicationEnabled() {
				t.Fatal("invalid publication context accepted")
			}
		})
	}
	m.Policy.Grants = all
	write()
	if _, _, e := c.Authority(); e == nil {
		t.Fatal("publication option accepted other downstream grants")
	}
	m.Policy.Grants = grants
	m.Policy.Autonomy = "auto-deploy"
	write()
	if _, _, e := c.Authority(); e == nil {
		t.Fatal("publication option accepted deploy ceiling")
	}
}

func TestMergeRequiresExplicitPilotCapabilityAndCannotDeploy(t *testing.T) {
	t.Setenv("AI_SDLC_RUNTIME_MODE", "verification")
	t.Setenv("AI_SDLC_INDEPENDENT_REVIEW", "true")
	t.Setenv("AI_SDLC_PUBLICATION", "true")
	t.Setenv("AI_SDLC_MERGE", "true")
	c, m := files(t)
	m.Policy.Repository = "os-santiago/homedir"
	m.Policy.Autonomy = "auto-merge-low"
	var grants []authority.Grant
	for _, g := range m.Policy.Grants {
		if g.Operation == "admit-issue" || g.Operation == "plan-admission" || g.Operation == "execute-work" || g.Operation == "verify-artifact" || g.Operation == "publish-candidate" || g.Operation == "merge-publication" {
			grants = append(grants, g)
		}
	}
	m.Policy.Grants = grants
	write := func() {
		raw, _ := json.Marshal(m.Policy)
		if os.WriteFile(c.PolicyPath, raw, 0600) != nil {
			t.Fatal("policy")
		}
	}
	write()
	if _, _, e := c.Authority(); e != nil || !MergeEnabled() {
		t.Fatal("explicit merge denied", e)
	}
	for _, change := range []struct{ name, value string }{{"AI_SDLC_MERGE", "false"}, {"AI_SDLC_MERGE", "unexpected"}, {"AI_SDLC_PUBLICATION", "false"}, {"AI_SDLC_INDEPENDENT_REVIEW", "false"}, {"AI_SDLC_RUNTIME_MODE", "candidate"}} {
		t.Run(change.name+change.value, func(t *testing.T) {
			t.Setenv(change.name, change.value)
			if _, _, e := c.Authority(); e == nil || MergeEnabled() {
				t.Fatal("invalid merge context accepted")
			}
		})
	}
	m.Policy.Repository = "os-santiago/saferus"
	write()
	if _, _, e := c.Authority(); e != nil {
		t.Fatal("reviewed Saferus denied", e)
	}
	m.Policy.Autonomy = "auto-deploy"
	write()
	if _, _, e := c.Authority(); e == nil {
		t.Fatal("merge accepted deployment ceiling")
	}
	m.Policy.Autonomy = "auto-merge-low"
	m.Policy.Repository = "os-santiago/ai-sdlc"
	write()
	if _, _, e := c.Authority(); e == nil {
		t.Fatal("merge escaped pilot")
	}
}

func TestMergeAcceptsTheRepositoryOfThisLoadsManifest(t *testing.T) {
	t.Cleanup(func() { project.SetInstalled(nil) })
	t.Setenv("AI_SDLC_RUNTIME_MODE", "verification")
	t.Setenv("AI_SDLC_INDEPENDENT_REVIEW", "true")
	t.Setenv("AI_SDLC_PUBLICATION", "true")
	t.Setenv("AI_SDLC_MERGE", "true")
	c, material := files(t)
	manifestPath := filepath.Join(filepath.Dir(c.PolicyPath), "manifest.json")
	t.Setenv("AI_SDLC_PROJECT_MANIFEST_PATH", manifestPath)
	manifest, _ := project.Builtin(project.Saferus)
	manifest.Repository = "example/project"
	if err := os.WriteFile(manifestPath, manifest.Canonical(), 0600); err != nil {
		t.Fatal(err)
	}
	p := material.Policy
	p.Repository = "example/project"
	p.Autonomy = "auto-merge-low"
	p.ProjectSHA256 = manifest.Digest()
	var grants []authority.Grant
	for _, g := range p.Grants {
		if g.Operation == "admit-issue" || g.Operation == "plan-admission" || g.Operation == "execute-work" || g.Operation == "verify-artifact" || g.Operation == "publish-candidate" || g.Operation == "merge-publication" {
			grants = append(grants, g)
		}
	}
	p.Grants = grants
	raw, _ := json.Marshal(p)
	if err := os.WriteFile(c.PolicyPath, raw, 0600); err != nil {
		t.Fatal(err)
	}
	project.SetInstalled(nil)
	if _, _, err := c.Authority(); err != nil || !project.Supported("example/project") {
		t.Fatal("the first load of a bound repository with merge was refused", err)
	}
}

func TestProvenanceCapabilityRequiresCompletePredecessorChain(t *testing.T) {
	for _, key := range []string{"AI_SDLC_PUBLICATION", "AI_SDLC_MERGE", "AI_SDLC_BUILD", "AI_SDLC_INDEPENDENT_REVIEW", "AI_SDLC_PROVENANCE"} {
		t.Setenv(key, "")
	}
	t.Setenv("AI_SDLC_RUNTIME_MODE", "maintenance")
	t.Setenv("AI_SDLC_PROVENANCE", "true")
	if ValidateMode() == nil || ProvenanceEnabled() {
		t.Fatal("maintenance enabled provenance")
	}
	t.Setenv("AI_SDLC_RUNTIME_MODE", "verification")
	for _, key := range []string{"AI_SDLC_INDEPENDENT_REVIEW", "AI_SDLC_PUBLICATION", "AI_SDLC_MERGE", "AI_SDLC_BUILD"} {
		if ProvenanceEnabled() {
			t.Fatal("missing predecessor accepted", key)
		}
		t.Setenv(key, "true")
	}
	if ValidateMode() != nil || !ProvenanceEnabled() {
		t.Fatal("complete capability chain rejected")
	}
	for _, option := range []string{"yes", "TRUE", "1"} {
		t.Setenv("AI_SDLC_PROVENANCE", option)
		if ValidateMode() == nil || ProvenanceEnabled() {
			t.Fatal("unknown capability accepted")
		}
	}
	t.Setenv("AI_SDLC_PROVENANCE", "false")
	if ValidateMode() != nil || ProvenanceEnabled() {
		t.Fatal("disabled capability")
	}
}

func TestReleaseRequiresCompleteExplicitCapabilities(t *testing.T) {
	values := map[string]string{"AI_SDLC_RUNTIME_MODE": "verification", "AI_SDLC_INDEPENDENT_REVIEW": "true", "AI_SDLC_PUBLICATION": "true", "AI_SDLC_MERGE": "true", "AI_SDLC_BUILD": "true", "AI_SDLC_PROVENANCE": "true", "AI_SDLC_RELEASE": "true"}
	for k, v := range values {
		t.Setenv(k, v)
	}
	if !ReleaseEnabled() {
		t.Fatal("complete release denied")
	}
	for key := range values {
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, "false")
			if ReleaseEnabled() {
				t.Fatal("incomplete release enabled")
			}
		})
	}
	t.Setenv("AI_SDLC_RELEASE", "TRUE")
	if ValidateMode() == nil {
		t.Fatal("unknown release boolean accepted")
	}
}

func TestAuthorityResolvesOnlyAPolicyBoundProjectManifest(t *testing.T) {
	t.Cleanup(func() { project.SetInstalled(nil) })
	c, material := files(t)
	dir := filepath.Dir(c.PolicyPath)
	manifestPath := filepath.Join(dir, "manifest.json")
	t.Setenv("AI_SDLC_PROJECT_MANIFEST_PATH", manifestPath)
	m, _ := project.Builtin(project.Saferus)
	m.Repository = "example/project"
	if err := os.WriteFile(manifestPath, m.Canonical(), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Authority(); err == nil {
		t.Fatal("a mounted manifest the policy does not bind was accepted")
	}
	bound := material.Policy
	bound.ProjectSHA256 = m.Digest()
	raw, _ := json.Marshal(bound)
	if err := os.WriteFile(c.PolicyPath, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Authority(); err != nil || !project.Supported("example/project") {
		t.Fatal("bound manifest refused", err)
	}
	bound.ProjectSHA256 = strings.Repeat("a", 64)
	raw, _ = json.Marshal(bound)
	if err := os.WriteFile(c.PolicyPath, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Authority(); err == nil || project.Supported("example/project") {
		t.Fatal("manifest with another digest accepted, or a stale manifest survived the failed load")
	}
	if err := os.Remove(manifestPath); err != nil {
		t.Fatal(err)
	}
	raw, _ = json.Marshal(material.Policy)
	if err := os.WriteFile(c.PolicyPath, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Authority(); err != nil || project.Supported("example/project") {
		t.Fatal("unbound policy must clear the installed manifest", err)
	}
}

// Admission feedback is off unless enabled, and only with verified
// publication (which holds the credential it writes with).
func TestAdmissionFeedbackRequiresPublication(t *testing.T) {
	t.Setenv("AI_SDLC_RUNTIME_MODE", "verification")
	t.Setenv("AI_SDLC_INDEPENDENT_REVIEW", "true")
	for _, c := range []struct {
		publication, feedback string
		valid, enabled        bool
	}{
		{"true", "", true, false},
		{"true", "false", true, false},
		{"true", "true", true, true},
		{"false", "true", false, false},
		{"", "true", false, false},
		{"true", "yes", false, false},
	} {
		t.Setenv("AI_SDLC_PUBLICATION", c.publication)
		t.Setenv("AI_SDLC_ADMISSION_FEEDBACK", c.feedback)
		if (ValidateMode() == nil) != c.valid || AdmissionFeedbackEnabled() != c.enabled {
			t.Fatalf("%+v: valid %v enabled %v", c, ValidateMode(), AdmissionFeedbackEnabled())
		}
	}
}
