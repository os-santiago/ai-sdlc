package main

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/execution"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/nochange"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/platform/metrics"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/steptrace"
)

// Each stopped candidate cycle is counted under the same bounded stage its
// log line names; an arbitrary error is counted only as its fixed category.
func TestCandidateStopCountsTheLoggedStage(t *testing.T) {
	for _, tc := range []struct {
		err   error
		stage string
	}{
		{execution.ControllerError{Stage: "model-provider"}, "model-provider"},
		{execution.ControllerError{Stage: "export"}, "export"},
		{execution.ControllerError{Stage: "capture-delta-build"}, "capture-delta-build"},
		{execution.ControllerError{Stage: "capture-claim-lapsed"}, "capture-claim-lapsed"},
		{execution.ControllerError{Stage: "repair-no-change"}, "repair-no-change"},
		{execution.ControllerError{Stage: "generation-no-change"}, "generation-no-change"},
		{execution.ControllerError{Stage: "capture-private path"}, "unknown"},
		{execution.ControllerError{Stage: "free text from os-santiago/private"}, "unknown"},
		{errors.New("pq: password authentication failed for user x"), "authority-or-storage"},
	} {
		before, _ := metrics.Default.Sample("ai_sdlc_stops_total", "worker", "candidate", tc.stage)
		line := candidateStopped(tc.err)
		// Only a step-budget stop without a change, or a refused capture,
		// carries a step trace.
		if !strings.HasPrefix(line, "candidate reconciliation stopped safely: "+tc.stage+" ") || strings.Contains(line, " trace=") {
			t.Fatal(line)
		}
		if after, _ := metrics.Default.Sample("ai_sdlc_stops_total", "worker", "candidate", tc.stage); after != before+1 {
			t.Fatal(tc.stage, before, after)
		}
	}
}

// A stopped model call names its request's sequence, how long the controller
// held it and what was left of its window; other stops carry no request.
func TestCandidateStopNamesTheStoppedModelRequest(t *testing.T) {
	line := candidateStopped(execution.ModelRequestStopForTest("model-publication-before-observation", 7, 115*time.Second, 184*time.Second))
	if !strings.HasPrefix(line, "candidate reconciliation stopped safely: model-publication-before-observation ") || !strings.Contains(line, " request=7 requestHeldSeconds=115 requestWindowLeftSeconds=184") {
		t.Fatal(line)
	}
	if line := candidateStopped(execution.ControllerError{Stage: "model-provider"}); strings.Contains(line, "request=") {
		t.Fatal(line)
	}
	// A provider that rate-limited the call past the gateway's retry window
	// is named in the worker's exit reason (issue #1634).
	line = candidateStopped(execution.ModelRequestStopForTest("model-provider-rate-limited", 3, 70*time.Second, 200*time.Second))
	if !strings.HasPrefix(line, "candidate reconciliation stopped safely: model-provider-rate-limited ") || !strings.Contains(line, " request=3 ") {
		t.Fatal(line)
	}
}

// A worker exit names SCC's original termination in the stop line, and its
// sanitized stderr tail in a separate operator-only line; other stops, and a
// worker exit without a record, carry neither.
func TestCandidateStopNamesSCCTermination(t *testing.T) {
	err := execution.WorkerExitStopForTest(1, true, executor.SCCTermination{Label: "signal:SIGKILL", RunEnded: false, Tail: "Error: model call failed\nat run (scc.js:1)"})
	line := candidateStopped(err)
	if line != "candidate reconciliation stopped safely: worker-exit cleanupPending=false workerExitCode=1 failureRecorded=true scc=signal:SIGKILL sccRunEnded=false" {
		t.Fatal(line)
	}
	if diagnostic := sccDiagnostic(err); diagnostic != `worker diagnostic (operator only, untrusted SCC output): scc=signal:SIGKILL stderr="Error: model call failed\nat run (scc.js:1)"` {
		t.Fatal(diagnostic)
	}
	for _, other := range []error{execution.WorkerExitStopForTest(1, true, executor.SCCTermination{}), execution.ControllerError{Stage: "export"}} {
		if line := candidateStopped(other); strings.Contains(line, "scc=") || sccDiagnostic(other) != "" {
			t.Fatal(line)
		}
	}
	if line := candidateStopped(execution.WorkerExitStopForTest(124, true, executor.SCCTermination{Label: "signal:SIGKILL", RunEnded: true})); !strings.HasSuffix(line, " workerExitCode=124 failureRecorded=true scc=signal:SIGKILL sccRunEnded=true") {
		t.Fatal(line)
	}
	if sccDiagnostic(execution.WorkerExitStopForTest(1, true, executor.SCCTermination{Label: "exit:7"})) != "" {
		t.Fatal("a record without a tail logged a diagnostic line")
	}
}

// A generation-no-change stop names its no-change diagnostic in the stop line
// (issue #1331): the cause from the fixed set and the bounded counts, never
// model text. Other stops, and counts out of bounds, carry none; the stop
// metric keeps the bare stage.
func TestCandidateStopNamesTheNoChangeDiagnostic(t *testing.T) {
	d := nochange.Classify(nochange.Observation{Turns: 7, Trace: &steptrace.Trace{Total: 2, Steps: []steptrace.Step{{Class: steptrace.ClassRead, OK: true}, {Class: steptrace.ClassSearch, OK: true}}}})
	line := candidateStopped(execution.NoChangeStopForTest(d))
	if line != "candidate reconciliation stopped safely: generation-no-change cleanupPending=false workerExitCode=10 failureRecorded=true noChange=model-gave-up noChangeCounts=t7.p0.f0.n2.r1.l0.s1.q0.e0.b0.h0.o0.x0.d0" {
		t.Fatal(line)
	}
	bad := nochange.Diagnostic{Cause: nochange.Other, Counts: nochange.Counts{Turns: 99, Steps: nochange.Unknown}}
	unknown := nochange.Diagnostic{Cause: "the model said no", Counts: nochange.Counts{Turns: 1, Steps: nochange.Unknown}}
	for _, other := range []error{execution.NoChangeStopForTest(bad), execution.NoChangeStopForTest(unknown), execution.WorkerExitStopForTest(10, true, executor.SCCTermination{}), execution.ControllerError{Stage: "export"}} {
		if line := candidateStopped(other); strings.Contains(line, "noChange") {
			t.Fatal(line)
		}
	}
}
