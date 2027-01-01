package verificationflow

import (
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/podtransport"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/secretscan"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/sourcefetch"
)

func TestDiagnosticsNeverIncludeUntrustedErrors(t *testing.T) {
	for _, err := range []error{errors.New("sensitive-fixture"), ControllerError{"sensitive-fixture"}, nil} {
		if DiagnosticStage(err) != "unknown" {
			t.Fatal("untrusted diagnostic")
		}
	}
	if DiagnosticStage(fmt.Errorf("wrapper: %w", ControllerError{"config"})) != "config" {
		t.Fatal("bounded wrapped stage")
	}
}

func TestDiagnosticKeepsTheStageBeforeAFailedCleanup(t *testing.T) {
	err := cleanupAfter{cause: ControllerError{"cleanup"}, stage: "baseline"}
	if DiagnosticStage(err) != "cleanup-after-baseline" {
		t.Fatal(DiagnosticStage(err))
	}
	var refused DecisionError
	if errors.As(cleanupAfter{cause: ControllerError{"cleanup"}, stage: "comparison"}, &refused) {
		t.Fatal("a failed cleanup must not expose the refusal it followed")
	}
	if DiagnosticStage(cleanupAfter{cause: ControllerError{"cleanup"}, stage: "sensitive-fixture"}) != "cleanup" {
		t.Fatal("unbounded stage")
	}
}

func TestDiagnosticNamesTheFailedCreateStep(t *testing.T) {
	for _, step := range []string{"fence", "ledger", "create", "acknowledge"} {
		stage := createStage("config", createStop{step})
		if DiagnosticStage(ControllerError{stage}) != "config-"+step {
			t.Fatal(stage)
		}
	}
	if createStage("baseline", errors.New("other")) != "baseline" {
		t.Fatal("unrefined stage changed")
	}
	if DiagnosticStage(ControllerError{"config-sensitive"}) != "unknown" || DiagnosticStage(ControllerError{"queue-fence"}) != "unknown" {
		t.Fatal("unbounded create step")
	}
}

func TestDiagnosticNamesTheBoundedSourceWait(t *testing.T) {
	for _, stage := range []string{"source", "source-rate-limited", "source-deadline"} {
		if got := DiagnosticStage(ControllerError{stage}); got != stage {
			t.Fatalf("got %q, want %q", got, stage)
		}
	}
	if DiagnosticStage(ControllerError{"source-sensitive-fixture"}) != "unknown" {
		t.Fatal("unbounded source step")
	}
}

// A definitive create refusal names its bounded reason (issue #1186): the
// beta's quota refusal reads config-refused-quota, not a bare stop.
func TestDiagnosticNamesTheCreateRefusalReason(t *testing.T) {
	for _, reason := range []string{"quota", "forbidden", "invalid", "not-found", "isolation", "config-unverified"} {
		stage := createStage("config", createStop{"refused-" + reason})
		if DiagnosticStage(ControllerError{stage}) != "config-refused-"+reason {
			t.Fatal(stage)
		}
		if DiagnosticStage(cleanupAfter{cause: ControllerError{"cleanup"}, stage: "tests-refused-" + reason}) != "cleanup-after-tests-refused-"+reason {
			t.Fatal("cleanup after", reason)
		}
	}
	if DiagnosticStage(ControllerError{"config-refused-sensitive"}) != "unknown" || DiagnosticStage(ControllerError{"queue-refused-quota"}) != "unknown" {
		t.Fatal("unbounded refusal reason")
	}
}

func TestDiagnosticKeepsTheRefinedStepAfterAFailedCleanup(t *testing.T) {
	stage := createStage("config", createStop{"acknowledge"})
	if got := DiagnosticStage(cleanupAfter{cause: ControllerError{"cleanup"}, stage: stage}); got != "cleanup-after-config-acknowledge" {
		t.Fatal(got)
	}
}

func TestDiagnosticNamesTheSourceRateLimit(t *testing.T) {
	if got := DiagnosticStage(ControllerError{"source-rate-limited"}); got != "source-rate-limited" {
		t.Fatal(got)
	}
	if got := DiagnosticStage(cleanupAfter{cause: ControllerError{"cleanup"}, stage: "source-rate-limited"}); got != "cleanup-after-source-rate-limited" {
		t.Fatal(got)
	}
	if DiagnosticStage(ControllerError{"source-sensitive"}) != "unknown" {
		t.Fatal("unbounded source detail")
	}
}

func TestDiagnosticNamesARefusalAndOnlyItsKnownReason(t *testing.T) {
	if got := DiagnosticStage(DecisionError{Reason: "candidate-failed"}); got != "refused-candidate-failed" {
		t.Fatal(got)
	}
	if got := DiagnosticStage(fmt.Errorf("wrapped: %w", DecisionError{Reason: "regression"})); got != "refused-regression" {
		t.Fatal(got)
	}
	if got := DiagnosticStage(DecisionError{Reason: "sensitive-fixture"}); got != "refused" {
		t.Fatal("unbounded refusal reason", got)
	}
	// A failed cleanup after a refusal keeps the existing cleanup diagnostic.
	if got := DiagnosticStage(cleanupAfter{cause: ControllerError{"cleanup"}, stage: "comparison"}); got != "cleanup-after-comparison" {
		t.Fatal(got)
	}
}

// Every refusal reason the repository test decision can return is nameable.
func TestEveryDecisionRefusalReasonIsKnown(t *testing.T) {
	raw, err := os.ReadFile("../repositorytests/decide.go")
	if err != nil {
		t.Fatal(err)
	}
	found := regexp.MustCompile(`result\(false, "([a-z-]+)"\)`).FindAllStringSubmatch(string(raw), -1)
	if len(found) < 5 {
		t.Fatal("decision reasons not found")
	}
	for _, m := range found {
		if !refusalReason(m[1]) {
			t.Fatalf("decision reason %q is not in the diagnostic allowlist", m[1])
		}
	}
}

func TestDiagnosticStageNamesAMissingSandboxRuntimeClass(t *testing.T) {
	if got := DiagnosticStage(ControllerError{"sandbox-runtime-class"}); got != "sandbox-runtime-class" {
		t.Fatal(got)
	}
	if got := DiagnosticStage(ControllerError{"sandbox-other"}); got != "unknown" {
		t.Fatal(got)
	}
}

// failedCheck is a RuntimeClass check failure with a reason, as
// podtransport.CheckRuntimeClass returns it.
func failedCheck(t *testing.T, status int) error {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
	defer server.Close()
	client, err := podtransport.NewClient(podtransport.Config{APIServer: server.URL, CA: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), BearerToken: strings.Repeat("x", 32)})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.CheckRuntimeClass(context.Background(), "kata")
	return err
}

func TestDiagnosticNamesTheRuntimeClassReasonAndKeepsTheStop(t *testing.T) {
	check := failedCheck(t, 404)
	err := podtransport.WithRuntimeClassReason(ControllerError{"sandbox-runtime-class"}, check)
	if got := DiagnosticStage(err); got != "sandbox-runtime-class-not-found" {
		t.Fatal(got)
	}
	// Handoff after a refused claim still proceeds exactly as before.
	if !SandboxUnavailable(err) || !SandboxUnavailable(ControllerError{"sandbox-runtime-class"}) {
		t.Fatal("sandbox stop no longer recognized")
	}
	// Only that exact stop counts: the same stage wrapped any other way could
	// come from a step after a claim, and other stages never count.
	for _, other := range []error{
		fmt.Errorf("later: %w", ControllerError{"sandbox-runtime-class"}),
		fmt.Errorf("later: %w", err),
		podtransport.WithRuntimeClassReason(fmt.Errorf("later: %w", ControllerError{"sandbox-runtime-class"}), check),
		podtransport.WithRuntimeClassReason(ControllerError{"queue"}, check),
		ControllerError{"sandbox-runtime-class-unknown"},
		nil,
	} {
		if SandboxUnavailable(other) {
			t.Fatal("non-exact sandbox stop treated as safe", other)
		}
	}
	// A reason never attaches to another stage.
	if got := DiagnosticStage(podtransport.WithRuntimeClassReason(ControllerError{"queue"}, check)); got != "queue" {
		t.Fatal(got)
	}
}

func TestDiagnosticNamesTheRepositoryTestsStep(t *testing.T) {
	for _, stage := range []string{
		"runs-deadline", "runs-renew", "runs-context", "candidate-import-renew", "candidate-import-fence", "candidate-unimported-success",
		"tests-observe-request", "baseline-observe-container", "candidate-import-transfer-timeout", "candidate-import-before-observe-request",
		"candidate-ready-after-state", "candidate-import-receipt",
	} {
		if got := DiagnosticStage(ControllerError{stage}); got != stage {
			t.Fatal("step not named", stage, got)
		}
		if got := DiagnosticStage(cleanupAfter{cause: ControllerError{"cleanup"}, stage: stage}); got != "cleanup-after-"+stage {
			t.Fatal("step lost after a failed cleanup", stage, got)
		}
	}
	for _, stage := range []string{"candidate-renew", "candidate-deadline", "runs-other", "reference-import-renew", "config-observe-request", "candidate-observe-other", "candidate-sensitive", "results-renew"} {
		if got := DiagnosticStage(ControllerError{stage}); got != "unknown" {
			t.Fatal("unbounded step named", stage, got)
		}
	}
	if testsStage("candidate", errors.New("other")) != "candidate" {
		t.Fatal("unrefined stage changed")
	}
}

// A refused repository-tests container adds its role and condition to the
// stop log (issue 950); the stage, the stop and its metric are unchanged.
func TestStopDetailNamesTheRefusedContainer(t *testing.T) {
	detailed := testsStop{cause: ControllerError{"tests-observe-container"}, detail: "tests:oom-killed"}
	if DiagnosticStage(detailed) != "tests-observe-container" || StopDetail(detailed) != "tests:oom-killed" {
		t.Fatal("container detail", DiagnosticStage(detailed), StopDetail(detailed))
	}
	if !errors.Is(detailed, ControllerError{"tests-observe-container"}) || SandboxUnavailable(detailed) {
		t.Fatal("stop changed")
	}
	for stage, detail := range map[string]string{
		"baseline-observe-container":                "install-runner:image-mismatch",
		"candidate-import-before-observe-container": "transfer:restarted",
		"candidate-ready-after-observe-service":     "service:signal",
		"tests-observe-service":                     "service:exit-nonzero",
		"candidate-observe-phase":                   "tests:oom-killed",
		"tests-observe-container":                   "tests:exit-nonzero:services-not-ready",
		"baseline-observe-phase":                    "install-runner:exit-nonzero:install-copy",
	} {
		err := fmt.Errorf("wrapped: %w", testsStop{cause: ControllerError{stage}, detail: detail})
		if DiagnosticStage(err) != stage || StopDetail(err) != detail {
			t.Fatal("detail lost", stage, StopDetail(err))
		}
		// A failed cleanup after the stop keeps the stage and the detail.
		after := cleanupAfter{cause: ControllerError{"cleanup"}, stage: stage, detail: testsDetailOf(err)}
		if DiagnosticStage(after) != "cleanup-after-"+stage || StopDetail(after) != detail {
			t.Fatal("detail lost after a failed cleanup", stage, StopDetail(after))
		}
	}
	// No detail without a known one on an observe-container or
	// observe-service stage.
	for _, err := range []error{
		ControllerError{"tests-observe-container"},
		testsStop{cause: ControllerError{"tests-observe-progress"}, detail: "tests:oom-killed"},
		testsStop{cause: ControllerError{"tests-observe-container"}, detail: "tests:OOMKilled"},
		testsStop{cause: ControllerError{"tests-observe-container"}, detail: "postgres:restarted"},
		testsStop{cause: ControllerError{"candidate-observe-other"}, detail: "tests:signal"},
		cleanupAfter{cause: ControllerError{"cleanup"}, stage: "tests-observe-container", detail: "tests:free text"},
		testsStop{cause: ControllerError{"tests-observe-container"}, detail: "tests:exit-nonzero:free text"},
		testsStop{cause: ControllerError{"tests-observe-container"}, detail: "tests:exit-nonzero:install-copy"},
		testsStop{cause: ControllerError{"tests-observe-container"}, detail: "service:exit-nonzero:run-error"},
		errors.New("tests:oom-killed"),
	} {
		if got := StopDetail(err); got != "" {
			t.Fatal("unbounded detail", err, got)
		}
	}
	if got := withTestsDetail(ControllerError{"tests-observe-phase"}, errors.New("other")); got != (ControllerError{"tests-observe-phase"}) {
		t.Fatal("stop without a detail changed", got)
	}
	// A secret refusal keeps its own detail.
	refused := DecisionError{Reason: SecretRefusal, Secret: secretscan.Finding{Rule: secretscan.RuleAWSAccessKeyID, PathClass: secretscan.ClassConfig}}
	if StopDetail(refused) != RefusalDetail(refused) || StopDetail(refused) == "" {
		t.Fatal("secret detail", StopDetail(refused))
	}
}

func TestSourceCredentialFailuresAreNamedStops(t *testing.T) {
	path := filepath.Join(t.TempDir(), "credential.json")
	// A credential bound to another repository: never used, never a fallback.
	document := `{"version":1,"host":"github.com","repository":"other/product","access":"read","token":"github_pat_` + strings.Repeat("F", 82) + `"}`
	if err := os.WriteFile(path, []byte(document), 0o400); err != nil {
		t.Fatal(err)
	}
	reader, err := sourcefetch.InstalledReader(path)
	if err != nil {
		t.Fatal(err)
	}
	runtime := Runtime{Source: reader}
	_, err = runtime.Source.Fetch(context.Background(), "fixture/product", strings.Repeat("a", 40))
	if got := sourceStage(context.Background(), err); got != "source-credential-invalid" {
		t.Fatal(got)
	}
	if strings.Contains(err.Error(), "github_pat_") {
		t.Fatal("credential in error")
	}
	if sourceStage(context.Background(), errors.New("other")) != "source" {
		t.Fatal("an unclassified source failure keeps the source stage")
	}
	for _, stage := range []string{"source-credential-rejected", "source-credential-invalid"} {
		if DiagnosticStage(ControllerError{stage}) != stage || DiagnosticStage(cleanupAfter{cause: ControllerError{"cleanup"}, stage: stage}) != "cleanup-after-"+stage {
			t.Fatal(stage)
		}
	}
}
