package main

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/execution"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/platform/metrics"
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
}
