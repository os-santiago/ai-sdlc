package execution

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/intake"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// ExternalRepairFixtureForTest is a published, merge-installed publication
// with the orchestrator's inputs, for external review repair derivation tests.
type ExternalRepairFixtureForTest struct {
	Admin, ReleaseManager, Orchestrator *store.DB
	Policy                              authority.Policy
	Identities                          map[string]authority.Identity
	Intake                              intake.Config
	Runtime                             RuntimeConfig
	Profile                             []byte
	Command                             Command
	PublicationID, CandidateID          string
}

func NewExternalRepairFixtureForTest(t *testing.T) ExternalRepairFixtureForTest {
	t.Helper()
	var lifecycle *lifecycleFixture
	published := newPublishedMergeFixture(t, func(f *lifecycleFixture) { lifecycle = f })
	u, e := url.Parse(os.Getenv("AI_SDLC_TEST_DATABASE_URL"))
	if e != nil {
		t.Fatal(e)
	}
	u.User = url.UserPassword("aisdlc_orchestrator", "orchestrator"+strings.Repeat("q", 40))
	orch, e := store.Open(context.Background(), u.String())
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { orch.Close() })
	var profile executor.Profile
	if e = json.Unmarshal(lifecycle.inputs.Profile, &profile); e != nil {
		t.Fatal(e)
	}
	model := ModelPolicy{Limits: store.ModelLimits{Calls: 4, InputBytes: 512 * 1024, OutputBytes: 128 * 1024}, ResponseLimit: 32 * 1024}
	return ExternalRepairFixtureForTest{Admin: published.Admin, ReleaseManager: published.DB, Orchestrator: orch, Policy: lifecycle.Material.Policy,
		Identities: lifecycle.Material.Identities, Intake: lifecycle.Config, Profile: append([]byte(nil), lifecycle.inputs.Profile...),
		Runtime: RuntimeConfig{Version: "ai-sdlc.candidate-runtime/v1", Profile: profile, ADev: string(lifecycle.inputs.ADev), Placement: lifecycle.placement, Model: model},
		Command: lifecycle.command, PublicationID: published.PublicationID, CandidateID: lifecycle.command.ID()}
}
