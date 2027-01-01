package execution

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/intake"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repositorytests"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/verification"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// RepairFixtureForTest bridges external-package flow tests to the existing
// isolated PostgreSQL journal fixture. It is compiled only by go test. Its
// generation/model/behavior effects are synthetic, not Kubernetes evidence.
type RepairFixtureForTest struct {
	Admin, Worker, Verifier, Orchestrator *store.DB
	Policy                                authority.Policy
	Identities                            map[string]authority.Identity
	Config                                intake.Config
	Command                               Command
	Runtime                               RuntimeConfig
	Profile                               []byte
	OriginalSource                        []byte
	Review                                store.ReviewRun
	Prepare                               func(*testing.T, string) (Prepared, *Lifecycle)
	PrepareOnly                           func(*testing.T, string) Prepared
	// TryPrepare claims and prepares without failing the test.
	TryPrepare    func(string) error
	LoadLifecycle LifecycleLoader
}

func NewRepairFixtureForTest(t *testing.T, enabled bool, ttl ...time.Duration) RepairFixtureForTest {
	t.Helper()
	return newRepairFixtureForTest(t, enabled, ttl, nil)
}

// NewToolRepairFixtureForTest is NewRepairFixtureForTest whose generation
// profile has a CI tool budget. With repositoryTools the policy binds a
// manifest that declares a CI tool, so the repair's assignment carries it;
// without, the repository declares none and the assignment carries no tools.
func NewToolRepairFixtureForTest(t *testing.T, repositoryTools bool) RepairFixtureForTest {
	t.Helper()
	return newRepairFixtureForTest(t, true, nil, func(f *fixture) {
		f.profileSeconds = 120
		f.profileTools = &executor.ToolProfile{Calls: 1, Seconds: 120}
		if repositoryTools {
			bindToolManifest(t, f)
		}
	})
}

// bindToolManifest binds a manifest that declares one offered CI tool
// (ToolSpecOf) to the fixture's policy, for a repository without a built-in
// reference (which no installed manifest can replace).
func bindToolManifest(t *testing.T, f *fixture) {
	t.Helper()
	m := project.Manifest{Version: project.ManifestVersion, Repository: "example/project", BaseBranch: "main",
		Publication:  project.Publication{Allow: []string{"**"}, MaxChangedFiles: 8, MaxChangedBytes: 65536, MaxFileBytes: 32768},
		Verification: &project.Verification{Command: []string{"pytest", "-q"}, Result: project.Result{ExitCode: true, JUnitPath: "report.xml"}, Repeat: 1},
		Tekton: &project.Tekton{Modules: map[string]project.TektonModule{"src": {Services: []string{}}},
			Tools: []project.TektonTool{{Name: "build_test", Pipeline: project.TektonMavenBuildTest}}}}
	if ToolSpecOf(m) == nil {
		t.Fatal("fixture manifest offers no tool")
	}
	project.SetInstalled(&m)
	t.Cleanup(func() { project.SetInstalled(nil) })
	f.manifest = &m
	f.Material.Policy.Repository = m.Repository
	f.Material.Policy.ProjectSHA256 = m.Digest()
	f.Config.Repository = m.Repository
	f.command.Repository = m.Repository
}

func NewKubeRepairFixtureForTest(t *testing.T, placement Placement, adev []byte) RepairFixtureForTest {
	t.Helper()
	return newRepairFixtureForTest(t, true, nil, func(f *fixture) {
		f.adevOverride = append([]byte(nil), adev...)
		f.profileSeconds = 120
		f.profileModel = "codex-cli"
		f.placementOverride = &placement
	})
}

// NewKubeRepairCompositionForTest creates only a synthetic captured predecessor.
// Both behavior verifications and both independent reviews run real controllers.
func NewKubeRepairCompositionForTest(t *testing.T, placement Placement, adev []byte, source workspacebundle.Bundle, changes map[string]string) RepairFixtureForTest {
	t.Helper()
	f, verifier, _ := verificationClaimFixture(t, func(f *fixture) {
		f.adevOverride = append([]byte(nil), adev...)
		f.profileSeconds = 600
		f.profileModel = "codex-cli"
		f.maxRepairs = 1
		f.placementOverride = &placement
		f.sourceOverride = &source
		f.candidateChanges = changes
		f.command.ExpiresAt = time.Now().Add(10 * time.Minute).UnixMilli()
	})
	return exportRepairFixture(t, f, verifier, store.ReviewRun{})
}

func newRepairFixtureForTest(t *testing.T, enabled bool, ttl []time.Duration, setup func(*fixture)) RepairFixtureForTest {
	t.Helper()
	f, verifier, r, c, summary := reviewFeedbackFixtureConfigured(t, []func(*fixture){func(f *fixture) {
		if setup != nil {
			setup(f)
		}
		if len(ttl) > 0 {
			f.command.ExpiresAt = time.Now().Add(ttl[0]).UnixMilli()
		}
		if enabled {
			f.maxRepairs = 1
		}
	}})
	if err := verifier.RejectReviewWithFeedback(context.Background(), c, summary); err != nil {
		t.Fatal(err)
	}
	return exportRepairFixture(t, f, verifier, r)
}

// CriterionConflictMessage is the reviewer's final answer of
// NewCriterionConflictRepairFixtureForTest: a request for changes that marks
// a criterion conflict (issue #1022).
const CriterionConflictMessage = "Criterion 4 asks for a unit test of the tie on level, but the SQL ORDER BY decides the tie, which a mocked unit test cannot observe.\nCRITERION-CONFLICT\nVERDICT: request_changes"

// NewCriterionConflictRepairFixtureForTest is NewRepairFixtureForTest with
// repair enabled whose review was rejected on a criterion conflict: the
// verifier recorded it with RejectReviewCriterionConflict.
func NewCriterionConflictRepairFixtureForTest(t *testing.T) RepairFixtureForTest {
	t.Helper()
	f, verifier, r := reviewJournalFixtureConfigured(t, nil, []func(*fixture){func(f *fixture) { f.maxRepairs = 1 }})
	passwords := map[string]string{}
	for role := range f.Material.Identities {
		passwords[role] = strings.ReplaceAll(role, "-", "_") + strings.Repeat("q", 40)
	}
	if e := f.Admin.ProvisionRolesForOptions(context.Background(), passwords, "verification", true); e != nil {
		t.Fatal(e)
	}
	c, summary := reviewFeedbackEffectsFinal(t, f.Admin, verifier, r, CriterionConflictMessage)
	if !summary.CriterionConflict() {
		t.Fatal("fixture summary marks no conflict")
	}
	if err := verifier.RejectReviewCriterionConflict(context.Background(), c, summary); err != nil {
		t.Fatal(err)
	}
	return exportRepairFixture(t, f, verifier, r)
}

func exportRepairFixture(t *testing.T, f *lifecycleFixture, verifier *store.DB, r store.ReviewRun) RepairFixtureForTest {
	t.Helper()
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
	if e = json.Unmarshal(f.inputs.Profile, &profile); e != nil {
		t.Fatal(e)
	}
	model := ModelPolicy{Limits: store.ModelLimits{Calls: 4, InputBytes: 512 * 1024, OutputBytes: 128 * 1024}, ResponseLimit: 32 * 1024}
	return RepairFixtureForTest{Admin: f.Admin, Worker: f.db, Verifier: verifier, Orchestrator: orch, Policy: f.Material.Policy, Identities: f.Material.Identities,
		Config: f.Config, Command: f.command, Runtime: RuntimeConfig{Version: "ai-sdlc.candidate-runtime/v1", Profile: profile, ADev: string(f.inputs.ADev), Placement: f.placement, Model: model},
		PrepareOnly: func(t *testing.T, id string) Prepared {
			t.Helper()
			claim, e := Claim(context.Background(), f.db, f.readyPolicy, id)
			if e != nil {
				t.Fatal(e)
			}
			p, e := prepare(context.Background(), f.db, f.load, claim, f.source)
			if e != nil {
				t.Fatal(e)
			}
			return p
		},
		TryPrepare: func(id string) error {
			claim, e := Claim(context.Background(), f.db, f.readyPolicy, id)
			if e != nil {
				return e
			}
			_, e = prepare(context.Background(), f.db, f.load, claim, f.source)
			return e
		},
		LoadLifecycle: f.loadLifecycle,
		Profile:       append([]byte(nil), f.inputs.Profile...), OriginalSource: append([]byte(nil), f.prepared.originalSource...), Review: r,
		Prepare: func(t *testing.T, id string) (Prepared, *Lifecycle) {
			t.Helper()
			claim, e := Claim(context.Background(), f.db, f.readyPolicy, id)
			if e != nil {
				t.Fatal("child claim", e)
			}
			p, e := prepare(context.Background(), f.db, f.load, claim, f.source)
			if e != nil {
				t.Fatal("child preparation", e)
			}
			l, e := OpenLifecycle(context.Background(), f.db, f.loadLifecycle, p)
			if e != nil {
				t.Fatal("child lifecycle", e)
			}
			return p, l
		},
	}
}

func RepairCommitFaultForTest(t *testing.T, role string) (*store.DB, <-chan struct{}) {
	return executionCommitFault(t, 1, role)
}

// CleanupRepairForTest records synthetic UID cleanup through the actual worker
// method; no Kubernetes operation is represented by this journal fixture.
func CleanupRepairForTest(t *testing.T, f RepairFixtureForTest, l *Lifecycle, id string) {
	t.Helper()
	var config, pod string
	if e := f.Admin.Pool.QueryRow(`SELECT config_uid,pod_uid FROM execution_lifecycles WHERE request_id=$1`, id).Scan(&config, &pod); e != nil {
		t.Fatal(e)
	}
	if e := f.Worker.ConfirmExecutionCleanup(context.Background(), l.durable, config, pod); e != nil {
		t.Fatal(e)
	}
}
func RejectRepairReviewForTest(t *testing.T, f RepairFixtureForTest, id string) store.ReviewRun {
	t.Helper()
	ctx := context.Background()
	r := passRepairVerification(t, f, id)
	claim, result := reviewFeedbackEffects(t, f.Admin, f.Verifier, r)
	if e := f.Verifier.RejectReviewWithFeedback(ctx, claim, result); e != nil {
		t.Fatal(e)
	}
	return r
}

// passRepairVerification passes verification id with a behavior proof and
// queues its independent review under the installed review digests.
func passRepairVerification(t *testing.T, f RepairFixtureForTest, id string) store.ReviewRun {
	t.Helper()
	ctx := context.Background()
	v, e := f.Verifier.ReadVerification(ctx, id)
	if e != nil {
		t.Fatal(e)
	}
	c, e := f.Verifier.ClaimVerification(ctx, id, v.PayloadDigest)
	if e != nil {
		t.Fatal(e)
	}
	// The proof the command's recipe requires (verificationflow.
	// ValidBehaviorProof), so a review repair of this candidate can be
	// derived: v2 with a passed decision for repository-tests/v1, v1 (five
	// resources) for the reference recipes.
	var command verification.Command
	if e = json.Unmarshal(v.Payload, &command); e != nil {
		t.Fatal(e)
	}
	kinds := []string{"config", "baseline", "candidate", "reference", "tests"}
	document := map[string]any{"version": "ai-sdlc.behavior-proof/v1"}
	if command.Recipe == repositorytests.Recipe {
		kinds = []string{"config", "baseline", "tests", "candidate"}
		decision, _ := json.Marshal(repositorytests.Decision{Passed: true, Summary: repositorytests.Summary{CandidateRuns: 1, TestReport: true}})
		document = map[string]any{"version": "ai-sdlc.behavior-proof/v2", "toolchainImage": "registry.example/toolchain@sha256:" + strings.Repeat("c", 64),
			"baselineResultSHA256": strings.Repeat("a", 64), "crossResultSHA256": strings.Repeat("b", 64), "candidateResultSHA256": strings.Repeat("d", 64),
			"decision": json.RawMessage(decision)}
	}
	resources := map[string]string{}
	for _, kind := range kinds {
		resources[kind] = store.NewID()
		effect, e := f.Verifier.BeginVerificationEffect(ctx, c, kind)
		if e != nil {
			t.Fatal(e)
		}
		if e = f.Verifier.AcknowledgeVerificationEffect(ctx, effect, resources[kind]); e != nil {
			t.Fatal(e)
		}
	}
	document["command"], document["resourceUIDs"], document["behaviorVerified"], document["publicationAuthorized"] = json.RawMessage(v.Payload), resources, true, false
	proof, _ := json.Marshal(document)
	if e = f.Verifier.ConfirmVerificationCleanup(ctx, c); e != nil {
		t.Fatal(e)
	}
	if e = f.Verifier.FinishVerificationWith(ctx, c, proof, kinds); e != nil {
		t.Fatal(e)
	}
	r, e := f.Verifier.QueueReview(ctx, id, authority.Digest(proof), f.Review.ProfileDigest, f.Review.ConfigurationDigest, f.Review.AssignmentDigest)
	if e != nil {
		t.Fatal(e)
	}
	return r
}

// FinishExportedExitForTest ends l's generation the way an exported nonzero
// exit does (candidate.ExportedExitCode: the launcher's step-budget or
// time-budget exit, or SCC's livelock exit, observed on pod) and runs the
// controller's own finishGeneration: export, then capture.
func FinishExportedExitForTest(t *testing.T, l *Lifecycle, pod string, exported []byte, code int32) (store.CandidateRecord, error) {
	t.Helper()
	end := &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), code: code, raw: exported}
	stage := "execution"
	return finishGeneration(context.Background(), l.db, l, end, nonzeroWorkerExit{code}, &stage)
}

// FinishModelFailureForTest ends l's generation the way a failed model call
// does since #1054: the controller stops the worker, which exits with the
// launcher's model-failure code on pod, and finishAfterModelFailure exports
// and captures it. The model call stop names request sequence.
func FinishModelFailureForTest(t *testing.T, l *Lifecycle, pod string, exported []byte, sequence uint64) (store.CandidateRecord, error) {
	t.Helper()
	end := &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), code: candidate.ModelFailureExitCode, raw: exported}
	stage := "model-provider"
	return finishAfterModelFailure(context.Background(), l.db, l, end, modelRequestStop{stop: ControllerError{stage}, sequence: sequence, held: 250 * time.Second, windowLeft: 49 * time.Second}, &stage)
}
