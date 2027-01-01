package flowconsole

import (
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// Issue #1634: a generation the controller stopped after a model call failed
// at the model provider names that call's stop, from the model-failure
// observation (migration 0091), as its diagnostic and as the factory cause:
// model-provider-rate-limited instead of the bare worker-exit-27. An older
// observation, a value outside the closed set or another exit code keeps the
// bare exit code.
func TestFactoryNamesTheModelProviderStop(t *testing.T) {
	base := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	for name, c := range map[string]struct {
		code      int
		modelStop string
		want      string
	}{
		"rate-limited":  {candidate.ModelFailureExitCode, "provider-rate-limited", "model-provider-rate-limited"},
		"provider":      {candidate.ModelFailureExitCode, "provider", "model-provider"},
		"too-large":     {candidate.ModelFailureExitCode, "provider-request-too-large", "model-provider-request-too-large"},
		"deadline":      {candidate.ModelFailureExitCode, "deadline", "model-deadline"},
		"gateway":       {candidate.ModelFailureExitCode, "gateway", "model-gateway"},
		"truncated":     {candidate.ModelFailureExitCode, "answer-truncated", "model-answer-truncated"},
		"older journal": {candidate.ModelFailureExitCode, "", "worker-exit-27"},
		"unknown value": {candidate.ModelFailureExitCode, "provider-exploded", "worker-exit-27"},
		"other exit":    {22, "provider-rate-limited", "worker-exit-22"},
	} {
		code := c.code
		j := store.FlowJournal{
			ObservedAt: base.Add(time.Hour),
			Executions: []store.FlowExecution{{ID: "execution-original", FlowLink: store.FlowLink{WorkItem: "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a41", Attempt: 1, Repository: "example/app"},
				State: "stopped", StopReason: "uncertain", ExitCode: &code, CreatedAt: base, UpdatedAt: base.Add(5 * time.Minute), ModelStop: c.modelStop}},
		}
		events := Derive(j, DeriveOptions{})
		stop := stopEvent(t, events)
		if stop.Diagnostic != c.want || stop.Kind != flowevent.KindStoppedSafely || stop.Attributes["exitCode"] == "" {
			t.Fatalf("%s: stop %+v", name, stop)
		}
		f := failedFlow(t, Factory(events, Status{}, base.Add(time.Hour)))
		if f.Cause != c.want || f.Station != "generation" {
			t.Fatalf("%s: flow %+v", name, f)
		}
	}
}
