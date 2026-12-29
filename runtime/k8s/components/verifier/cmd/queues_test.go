package main

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/platform/metrics"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/podtransport"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repairflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repositorytests"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/reviewflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/secretscan"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/verificationflow"
	core "k8s.io/api/core/v1"
)

func TestPublicationFailureNeverPrecedesCleanupOrStarvesNextCycle(t *testing.T) {
	for _, reviewState := range []string{"", "rejected", "review-passed"} {
		t.Run(reviewState, func(t *testing.T) {
			var calls []string
			review := func(context.Context) (string, error) {
				calls = append(calls, "review-cleanup-and-poll")
				return reviewState, nil
			}
			verify := func(context.Context) (string, error) {
				calls = append(calls, "verification-cleanup-and-poll")
				return "behavior-verified", nil
			}
			handoff := func(context.Context) (bool, error) {
				calls = append(calls, "handoff")
				return false, errors.New("stale proof")
			}
			reconcileQueues(context.Background(), review, verify, handoff)
			reconcileQueues(context.Background(), review, verify, handoff)
			want := []string{"review-cleanup-and-poll", "verification-cleanup-and-poll", "handoff", "review-cleanup-and-poll", "verification-cleanup-and-poll", "handoff"}
			if !reflect.DeepEqual(calls, want) {
				t.Fatal(calls)
			}
		})
	}
}

func TestUncertainCleanupStopsHandoff(t *testing.T) {
	for _, stage := range []string{"review", "verification"} {
		calls := 0
		review := func(context.Context) (string, error) {
			if stage == "review" {
				return "cleanup-uncertain", reviewflow.ControllerError{Stage: "cleanup", CleanupPending: true}
			}
			return "review-passed", nil
		}
		verify := func(context.Context) (string, error) { return "cleanup-pending", errors.New("cleanup pending") }
		reconcileQueues(context.Background(), review, verify, func(context.Context) (bool, error) { calls++; return true, nil })
		if calls != 0 {
			t.Fatal("handoff bypassed uncertain cleanup")
		}
	}
}

// A missing sandbox RuntimeClass stops only new claims: each poll has already
// finished its cleanup, so verification still runs and approved work is still
// handed off in the same cycle.
func TestMissingSandboxClassStillHandsOffApprovedWork(t *testing.T) {
	reviewSandbox := func(context.Context) (string, error) {
		return "sandbox-runtime-class-unavailable", reviewflow.ControllerError{Stage: "sandbox-runtime-class"}
	}
	verifySandbox := func(context.Context) (string, error) {
		return "sandbox-runtime-class-unavailable", verificationflow.ControllerError{Stage: "sandbox-runtime-class"}
	}
	verifyIdle := func(context.Context) (string, error) { return "", nil }
	reviewIdle := func(context.Context) (string, error) { return "", nil }
	for label, polls := range map[string][2]queuePoll{
		"review":       {reviewSandbox, verifyIdle},
		"verification": {reviewIdle, verifySandbox},
		"both":         {reviewSandbox, verifySandbox},
	} {
		calls := 0
		reconcileQueues(context.Background(), polls[0], polls[1], func(context.Context) (bool, error) { calls++; return true, nil })
		if calls != 1 {
			t.Fatal(label, "handoff blocked by the sandbox class check")
		}
	}
	// Other verification failures still stop the handoff.
	calls := 0
	reconcileQueues(context.Background(), reviewIdle, func(context.Context) (string, error) {
		return "stopped", verificationflow.ControllerError{Stage: "pod"}
	}, func(context.Context) (bool, error) { calls++; return true, nil })
	if calls != 0 {
		t.Fatal("handoff ran after a post-claim verification failure")
	}
}

// Every "stopped safely" line is counted under its loop and the same bounded
// stage the line names.
func TestStoppedLoopsAreCountedUnderTheLoggedStage(t *testing.T) {
	count := func(loop, stage string) float64 {
		v, _ := metrics.Default.Sample("ai_sdlc_stops_total", "verifier", loop, stage)
		return v
	}
	review, verification, handoff := count("review", "model-provider"), count("verification", "refused-regression"), count("publication-handoff", metrics.Unclassified)
	reconcileQueues(context.Background(),
		func(context.Context) (string, error) { return "", reviewflow.ControllerError{Stage: "model-provider"} },
		func(context.Context) (string, error) { return "", nil }, nil)
	reconcileQueues(context.Background(), nil,
		func(context.Context) (string, error) {
			return "", verificationflow.DecisionError{Reason: "regression"}
		}, nil)
	reconcileQueues(context.Background(), nil,
		func(context.Context) (string, error) { return "", nil },
		func(context.Context) (bool, error) { return false, errors.New("stale proof") })
	if count("review", "model-provider") != review+1 || count("verification", "refused-regression") != verification+1 || count("publication-handoff", metrics.Unclassified) != handoff+1 {
		t.Fatal("stop not counted under its loop and stage")
	}
}

// A secret refusal's log line names its rule and path class and nothing
// else from the candidate; its metric keeps the bounded stage alone.
func TestSecretRefusalLogNamesOnlyTheRuleAndPathClass(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)
	count := func() float64 {
		v, _ := metrics.Default.Sample("ai_sdlc_stops_total", "verifier", "verification", "refused-candidate-secret")
		return v
	}
	before := count()
	reconcileQueues(context.Background(), nil, func(context.Context) (string, error) {
		return "", verificationflow.DecisionError{Reason: verificationflow.SecretRefusal,
			Secret: secretscan.Finding{Rule: secretscan.RuleAWSAccessKeyID, PathClass: secretscan.ClassConfig}}
	}, nil)
	if !strings.HasSuffix(buf.String(), "verification reconciliation stopped safely: refused-candidate-secret rule=aws-access-key-id class=config\n") {
		t.Fatalf("log = %q", buf.String())
	}
	if count() != before+1 {
		t.Fatal("secret refusal not counted under its stage")
	}
}

// A refusal's failed-run excerpts follow its stop line, one quoted line each,
// labelled operator-only, and never as a stop line that tools collect.
func TestRefusalLogsItsRunDiagnosticsForOperators(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)
	reconcileQueues(context.Background(), nil, func(context.Context) (string, error) {
		return "", verificationflow.DecisionError{Reason: "baseline-failing", Diagnostics: []verificationflow.RunDiagnostic{
			{Run: "baseline", Repetition: 1, ExitCode: 1, Text: "[ERROR] Non-resolvable import POM\n[INFO] BUILD FAILURE"}}}
	}, nil)
	lines := strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
	if len(lines) != 2 || !strings.HasSuffix(lines[0], "verification reconciliation stopped safely: refused-baseline-failing") ||
		!strings.HasSuffix(lines[1], `verification diagnostic (operator only, untrusted repository output): run=baseline repetition=1 exitCode=1 output="[ERROR] Non-resolvable import POM\n[INFO] BUILD FAILURE"`) ||
		strings.Contains(lines[1], "stopped safely") {
		t.Fatalf("log = %q", buf.String())
	}
}

// A runner's own failure code (issue 958) reaches the stop line as
// <role>:exit-nonzero:<code> only when the container's termination message
// is exactly an enumerated code; any other message is dropped, and the
// metric keeps the stage alone either way.
func TestRunnerFailureCodeReachesTheStopLineOnlyWhenEnumerated(t *testing.T) {
	id := "containerd://" + strings.Repeat("c", 64)
	status := func(exit int32, message string) core.ContainerStatus {
		return core.ContainerStatus{Name: "tests", ContainerID: id, State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: exit, Reason: "Error", Message: message, ContainerID: id}}}
	}
	for message, want := range map[string]string{
		repositorytests.RunnerFailureServicesNotReady: "tests-observe-container tests:exit-nonzero:services-not-ready",
		repositorytests.RunnerFailureTreeNotReady:     "tests-observe-container tests:exit-nonzero:tree-not-ready",
		"services-not-ready\n":                        "tests-observe-container tests:exit-nonzero",
		"services-not-ready\nverdict=pass":            "tests-observe-container tests:exit-nonzero",
		repositorytests.RunnerFailureInstallCopy:      "tests-observe-container tests:exit-nonzero",
		strings.Repeat("services-not-ready", 300):     "tests-observe-container tests:exit-nonzero",
		"free text from the repository":               "tests-observe-container tests:exit-nonzero",
		"":                                            "tests-observe-container tests:exit-nonzero",
	} {
		var buf bytes.Buffer
		log.SetOutput(&buf)
		before, _ := metrics.Default.Sample("ai_sdlc_stops_total", "verifier", "verification", "tests-observe-container")
		reconcileQueues(context.Background(), nil, func(context.Context) (string, error) {
			return "", verificationflow.TestsStopForTest("tests-observe-container", podtransport.ContainerFailureForTest("tests", status(1, message)))
		}, nil)
		log.SetOutput(os.Stderr)
		if !strings.HasSuffix(buf.String(), "verification reconciliation stopped safely: "+want+"\n") {
			t.Fatalf("message %q: log = %q", message, buf.String())
		}
		if after, _ := metrics.Default.Sample("ai_sdlc_stops_total", "verifier", "verification", "tests-observe-container"); after != before+1 {
			t.Fatal("stop not counted under its stage alone", message)
		}
	}
}

// A repair handoff failure is counted once under repair-handoff with its
// bounded stage, with or without publication, and never as a publication
// stop (#1015). Publication still runs and keeps its own error.
func TestRepairFailureIsNeverAPublicationStop(t *testing.T) {
	count := func(loop, stage string) float64 {
		v, _ := metrics.Default.Sample("ai_sdlc_stops_total", "verifier", loop, stage)
		return v
	}
	failed := func(context.Context) (bool, error) {
		_, err := repairflow.VerificationHandoff(context.Background(), nil, nil)
		return false, err
	}
	verify := func(context.Context) (string, error) { return "", nil }
	repair, publication := count("repair-handoff", "configuration"), count("publication-handoff", metrics.Unclassified)
	reconcileQueues(context.Background(), nil, verify, repairThenPublish(failed, nil))
	if count("repair-handoff", "configuration") != repair+1 || count("publication-handoff", metrics.Unclassified) != publication {
		t.Fatal("repair failure without publication")
	}
	published := 0
	publish := func(context.Context) (bool, error) { published++; return true, errors.New("publication") }
	sent, err := repairThenPublish(failed, publish)(context.Background())
	if !sent || err == nil || err.Error() != "publication" || published != 1 || count("repair-handoff", "configuration") != repair+2 {
		t.Fatal("repair failure with publication", sent, err, published)
	}
}

// Issue #1856: a response-policy stop line names the rules that refused the
// reviewer's answer, from a closed set, after the unchanged stage; values
// outside that set and other stages print nothing more, and the metric keeps
// the stage alone.
func TestReviewResponsePolicyLogNamesOnlyTheClosedSetRule(t *testing.T) {
	count := func() float64 {
		v, _ := metrics.Default.Sample("ai_sdlc_stops_total", "verifier", "review", "model-response-policy")
		return v
	}
	for name, c := range map[string]struct {
		err  reviewflow.ControllerError
		want string
	}{
		"rule":         {reviewflow.ControllerError{Stage: "model-response-policy", Refusal: "tool-arguments"}, "independent review stopped safely: model-response-policy refusal=tool-arguments\n"},
		"reasked":      {reviewflow.ControllerError{Stage: "model-response-policy", Refusal: "reask-approval", FirstRefusal: "verdict-last-line"}, "independent review stopped safely: model-response-policy refusal=reask-approval first=verdict-last-line\n"},
		"cleanup":      {reviewflow.ControllerError{Stage: "model-response-policy", CleanupPending: true, Refusal: "verdict-fence"}, "independent review stopped safely: model-response-policy refusal=verdict-fence\n"},
		"unknown-rule": {reviewflow.ControllerError{Stage: "model-response-policy", Refusal: "VERDICT: approve"}, "independent review stopped safely: model-response-policy\n"},
		"unknown-first": {reviewflow.ControllerError{Stage: "model-response-policy", Refusal: "tool-count", FirstRefusal: "free text"},
			"independent review stopped safely: model-response-policy refusal=tool-count\n"},
		"other-stage": {reviewflow.ControllerError{Stage: "model-evidence", Refusal: "tool-count"}, "independent review stopped safely: model-evidence\n"},
	} {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			log.SetOutput(&buf)
			defer log.SetOutput(os.Stderr)
			before := count()
			reconcileQueues(context.Background(), func(context.Context) (string, error) { return "", c.err }, func(context.Context) (string, error) { return "", nil }, nil)
			if !strings.HasSuffix(buf.String(), c.want) {
				t.Fatalf("log = %q", buf.String())
			}
			if c.err.Stage == "model-response-policy" && count() != before+1 {
				t.Fatal("stop not counted under its stage alone")
			}
		})
	}
}
