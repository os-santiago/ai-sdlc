package flowconsole

import (
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// Issue #1831: a generation the launcher's syntax gate refused (exit 29)
// stops as generation-syntax, a failed execution, naming the first
// unparseable file's base name and line from the observation (migration
// 0106). A row without a location, or with an invalid one, names the stage
// alone; a neighbouring exit keeps its bare code.
func TestFlowConsoleNamesTheGenerationSyntaxStop(t *testing.T) {
	base := time.Date(2026, 12, 27, 9, 0, 0, 0, time.UTC)
	for name, c := range map[string]struct {
		code                 int
		path                 string
		line                 int
		want, file, wantLine string
		kind                 string
	}{
		"location":      {candidate.SyntaxInvalidExitCode, "src/context_peer/gateway.py", 1397, "generation-syntax", "gateway.py", "1397", flowevent.KindFailed},
		"line unknown":  {candidate.SyntaxInvalidExitCode, "pkg/m.py", 0, "generation-syntax", "m.py", "", flowevent.KindFailed},
		"underscore":    {candidate.SyntaxInvalidExitCode, "pkg/__init__.py", 2, "generation-syntax", "file:__init__.py", "2", flowevent.KindFailed},
		"dot file":      {candidate.SyntaxInvalidExitCode, ".eslintrc.json", 1, "generation-syntax", "file:.eslintrc.json", "1", flowevent.KindFailed},
		"module":        {candidate.SyntaxInvalidExitCode, "module.py", 4, "generation-syntax", "module.py", "4", flowevent.KindFailed},
		"older journal": {candidate.SyntaxInvalidExitCode, "", 0, "generation-syntax", "", "", flowevent.KindFailed},
		"invalid path":  {candidate.SyntaxInvalidExitCode, "../x.py", 3, "generation-syntax", "", "", flowevent.KindFailed},
		"other exit":    {candidate.UnbuiltFinalEditExitCode, "src/a.py", 3, "worker-exit-28", "", "", flowevent.KindStoppedSafely},
		// Issue #1865: a launcher budget that ended the generation names the
		// stop, a safe stop, with the same syntax detail.
		"time budget":         {candidate.TimeBudgetSyntaxExitCode, "src/context_peer/autoupdate.py", 121, "engine-budget-seconds", "autoupdate.py", "121", flowevent.KindStoppedSafely},
		"step budget":         {candidate.StepBudgetSyntaxExitCode, "pkg/__init__.py", 2, "engine-budget-steps", "file:__init__.py", "2", flowevent.KindStoppedSafely},
		"budget, no location": {candidate.TimeBudgetSyntaxExitCode, "", 0, "engine-budget-seconds", "", "", flowevent.KindStoppedSafely},
		"next code":           {32, "src/a.py", 3, "worker-exit-32", "", "", flowevent.KindStoppedSafely},
	} {
		code := c.code
		j := store.FlowJournal{
			ObservedAt: base.Add(time.Hour),
			Executions: []store.FlowExecution{{ID: "execution-original", FlowLink: store.FlowLink{WorkItem: "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a41", Attempt: 1, Repository: "example/app"},
				State: "stopped", StopReason: "uncertain", ExitCode: &code, CreatedAt: base, UpdatedAt: base.Add(5 * time.Minute), SyntaxPath: c.path, SyntaxLine: c.line}},
		}
		events := Derive(j, DeriveOptions{})
		stop := stopEvent(t, events)
		if stop.Diagnostic != c.want || stop.Kind != c.kind || stop.Attributes["syntaxFile"] != c.file || stop.Attributes["syntaxLine"] != c.wantLine {
			t.Fatalf("%s: stop %+v", name, stop)
		}
		if err := stop.Validate(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		f := failedFlow(t, Factory(events, Status{}, base.Add(time.Hour)))
		category := "generation-stopped"
		if c.kind == flowevent.KindFailed {
			category = "generation-refused"
		}
		if f.Cause != c.want || f.Station != "generation" || f.Category != category {
			t.Fatalf("%s: flow %+v", name, f)
		}
	}
}
