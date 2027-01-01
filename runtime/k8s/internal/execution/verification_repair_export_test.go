package execution

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/failuresummary"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repair"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// VerificationRepairSecretForTest is a secret-named manifest env value; a
// summary entry containing it must never reach a child.
const VerificationRepairSecretForTest = "fixtureSecretValue42"

// VerificationRepairOptionsForTest selects the fixture's installation.
type VerificationRepairOptionsForTest struct {
	// Disabled installs a profile without verificationRepair (review repair
	// only), as an installation that never opted in.
	Disabled bool
	// NoTestReport installs a manifest whose verification has no JUnit report.
	NoTestReport bool
	// Tools gives the generation profile CI tools and the manifest a CI
	// tool, so a repair needs executor.MinRepairCalls (3) remaining calls.
	Tools bool
	// NoRepositoryTools, with Tools, keeps the manifest without CI tools: the
	// repair's assignment carries none, so one remaining call is enough.
	NoRepositoryTools bool
	// Summary replaces the recorded failure summary.
	Summary *failuresummary.Summary
	// Reason records a fixed feedback refusal (missing tests:
	// "no-test-change", "no-failing-test"; publication scope:
	// "out-of-publication-scope", "delta-too-large") with the empty summary
	// instead of "candidate-failed".
	Reason string
	// IssueBodyPrefix starts the issue body, for example the module
	// declaration of a "module-mismatch" refusal.
	IssueBodyPrefix string
	// Analysis installs a manifest whose verification declares analysis
	// commands (ruff check and ruff format --check); with Reason
	// "candidate-analysis" and Summary, the refusal records that analysis
	// summary (issue #1872).
	Analysis bool
	// AnalysisCommands, with Analysis, replaces the two ruff commands.
	AnalysisCommands [][]string
	// PerKind installs the per-kind repair budget (maxRepairs 2, issue
	// #1876): one verification repair and one review repair per issue.
	PerKind bool
	// ReviewFirst leaves the original candidate's verification queued,
	// unrefused, so a test can pass it and reject its review instead.
	ReviewFirst bool
}

// NewVerificationRepairFixtureForTest refuses a captured original candidate
// with "candidate-failed" under its live claim, recording the failure record
// and the refusal fact exactly as an installation with verification repair
// enabled does. Kubernetes effects are synthetic UIDs; every database write
// goes through the component roles provisioned for verification repair.
func NewVerificationRepairFixtureForTest(t *testing.T, o VerificationRepairOptionsForTest) (RepairFixtureForTest, string) {
	t.Helper()
	ctx := context.Background()
	f, verifier, r := verificationClaimFixture(t, func(f *fixture) {
		m := project.Manifest{Version: project.ManifestVersion, Repository: "example/project", BaseBranch: "main",
			Publication:  project.Publication{Allow: []string{"**"}, MaxChangedFiles: 8, MaxChangedBytes: 65536, MaxFileBytes: 32768},
			Verification: &project.Verification{Command: []string{"pytest", "-q"}, Result: project.Result{ExitCode: true, JUnitPath: "report.xml"}, Env: map[string]string{"API_TOKEN": VerificationRepairSecretForTest}, Repeat: 1}}
		if o.NoTestReport {
			m.Verification.Result.JUnitPath = ""
		}
		if o.Analysis {
			m.Verification.Analysis = &project.Analysis{Commands: [][]string{{"ruff", "check", "--no-cache", "."}, {"ruff", "format", "--check", "--no-cache", "."}}, TimeoutSeconds: 60}
			if o.AnalysisCommands != nil {
				m.Verification.Analysis.Commands = o.AnalysisCommands
			}
		}
		if o.Tools && !o.NoRepositoryTools {
			m.Tekton = &project.Tekton{Modules: map[string]project.TektonModule{"src": {Services: []string{}}},
				Tools: []project.TektonTool{{Name: "build_test", Pipeline: project.TektonMavenBuildTest}}}
		}
		project.SetInstalled(&m)
		t.Cleanup(func() { project.SetInstalled(nil) })
		f.manifest = &m
		f.Material.Policy.Repository = m.Repository
		f.Material.Policy.ProjectSHA256 = m.Digest()
		f.Config.Repository = m.Repository
		f.command.Repository = m.Repository
		f.maxRepairs = 1
		if o.PerKind {
			f.maxRepairs = executor.MaxRepairsPerKind
		}
		f.verificationRepair = !o.Disabled
		f.issueBodyPrefix = o.IssueBodyPrefix
		if o.Tools {
			f.profileSeconds = 600
			f.profileTools = &executor.ToolProfile{Calls: 1, Seconds: 120}
		}
	})
	passwords := map[string]string{}
	for role := range f.Material.Identities {
		passwords[role] = strings.ReplaceAll(role, "-", "_") + strings.Repeat("q", 40)
	}
	if e := f.Admin.ProvisionRolesForVerificationRepair(ctx, passwords, "verification", true, false, false, false, false, false, false, false, false, true); e != nil {
		t.Fatal(e)
	}
	summary := failuresummary.Summary{FailingTests: []string{"tests.test_words.test_count_words_longer"}, CompilerErrors: []failuresummary.Location{{Path: "src/" + VerificationRepairSecretForTest + ".py", Line: 3}}}
	if o.Summary != nil {
		summary = *o.Summary
	}
	reason := store.VerificationFailureReason
	if o.Reason == repair.AnalysisRefusal {
		reason = o.Reason
	} else if o.Reason != "" {
		reason, summary = o.Reason, failuresummary.Empty()
	}
	if !o.ReviewFirst {
		refuseRepairable(t, f.Admin, verifier, r.ID, reason, summary)
	}
	// The installed independent review's public digests; a repaired
	// candidate is reviewed under them.
	review := store.ReviewRun{ProfileDigest: authority.Digest([]byte("review profile")), ConfigurationDigest: authority.Digest([]byte("review configuration")),
		AssignmentDigest: authority.Digest([]byte("review assignment"))}
	return exportRepairFixture(t, f, verifier, review), r.ID
}

// RefuseRepairableForTest refuses a queued verification "candidate-failed"
// with a failure record and refusal fact, through the verifier role.
func RefuseRepairableForTest(t *testing.T, f RepairFixtureForTest, id string) {
	t.Helper()
	refuseRepairable(t, f.Admin, f.Verifier, id, store.VerificationFailureReason, failuresummary.Summary{FailingTests: []string{"tests.test_words.test_again"}, CompilerErrors: []failuresummary.Location{}})
}

// RefuseMissingTestsForTest refuses a queued verification with a
// missing-tests reason, its empty-summary record and refusal fact, through
// the verifier role.
func RefuseMissingTestsForTest(t *testing.T, f RepairFixtureForTest, id, reason string) {
	t.Helper()
	refuseRepairable(t, f.Admin, f.Verifier, id, reason, failuresummary.Empty())
}

// RefuseAnalysisForTest refuses a queued verification "candidate-analysis"
// with its analysis summary's record and refusal fact, through the verifier
// role.
func RefuseAnalysisForTest(t *testing.T, f RepairFixtureForTest, id string, summary failuresummary.Summary) {
	t.Helper()
	refuseRepairable(t, f.Admin, f.Verifier, id, repair.AnalysisRefusal, summary)
}

// failureRecord is verificationflow.FailureRecord (that package imports this
// one).
func failureRecord(r store.VerificationRequest, reason, tree string, summary failuresummary.Summary) []byte {
	record, _ := json.Marshal(struct {
		Version               string                 `json:"version"`
		VerificationID        string                 `json:"verificationId"`
		PayloadDigest         string                 `json:"payloadDigest"`
		Reason                string                 `json:"reason"`
		CandidateTreeSHA256   string                 `json:"candidateTreeSHA256"`
		CandidateResultSHA256 string                 `json:"candidateResultSHA256"`
		Summary               failuresummary.Summary `json:"summary"`
	}{recordVersion(summary), r.ID, r.PayloadDigest, reason, tree, authority.Digest([]byte("candidate results")), summary})
	return record
}

func refuseRepairable(t *testing.T, admin, verifier *store.DB, id, reason string, summary failuresummary.Summary) {
	t.Helper()
	ctx := context.Background()
	r, e := verifier.ReadVerification(ctx, id)
	if e != nil {
		t.Fatal(e)
	}
	c, e := verifier.ClaimVerification(ctx, r.ID, r.PayloadDigest)
	if e != nil {
		t.Fatal(e)
	}
	for _, kind := range []string{"config", "baseline", "candidate", "reference", "tests"} {
		effect, e := verifier.BeginVerificationEffect(ctx, c, kind)
		if e != nil {
			t.Fatal(e)
		}
		if e = verifier.AcknowledgeVerificationEffect(ctx, effect, store.NewID()); e != nil {
			t.Fatal(e)
		}
	}
	if e = verifier.ConfirmVerificationCleanup(ctx, c); e != nil {
		t.Fatal(e)
	}
	var tree string
	if e = admin.Pool.QueryRow(`SELECT candidate_tree_sha256 FROM execution_candidates WHERE request_id=$1`, r.CandidateID).Scan(&tree); e != nil {
		t.Fatal(e)
	}
	record := failureRecord(r, reason, tree, summary)
	if reason != store.VerificationFailureReason {
		// Only an installation that enables verification repair records a
		// missing-tests refusal's record.
		if e = verifier.StopVerificationWithFailure(ctx, c, r.PayloadDigest, record); e == nil {
			t.Fatal("a missing-tests record without verification repair")
		}
	}
	if e = verifier.StopVerificationWithRepairableFailure(ctx, c, r.PayloadDigest, record); e != nil {
		t.Fatal("repairable refusal", e)
	}
}

// recordVersion is verificationflow's record version for summary: v4 for
// an analysis summary, v2 only when a compiler error carries a message.
func recordVersion(summary failuresummary.Summary) string {
	if failuresummary.HasAnalysis(summary) {
		return "ai-sdlc.verification-failure/v4"
	}
	if failuresummary.HasMessages(summary) {
		return "ai-sdlc.verification-failure/v2"
	}
	return "ai-sdlc.verification-failure/v1"
}
