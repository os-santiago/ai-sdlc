package flowconsole

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// evalReportFixtures are the /api/factory and /api/work documents that
// tools/evaluation/eval_report.py's golden tests join: each is the console's
// own Factory and Work over a flow-console fixture, cut at an observation
// time. The test fails when the documents the console would serve drift from
// the committed ones; AI_SDLC_UPDATE_EVAL_FIXTURES=1 rewrites them.
var evalReportFixtures = []struct {
	name, source string
	now          time.Time
}{
	// Evaluation battery 35, served live; the console retained issues 276 and 277.
	{"battery-35", "live-battery-35.jsonl", time.Date(2026, 11, 26, 8, 30, 0, 0, time.UTC)},
	// Batteries 29 and 30, observed while issue 195 was generating.
	{"battery-29-partial", "evaluation-batteries-29-30.jsonl", time.Date(2026, 11, 25, 16, 10, 0, 0, time.UTC)},
	// The live snapshot of 2026-12-01: issues 1, 2 and 14 of the public fork.
	{"quarkus-live", "factory-live-2026-12-01.jsonl", liveFactoryNow},
	// The same snapshot with one engine self-report per execution attempt
	// (issue #1671): every document field but the engine blocks and totals
	// must equal quarkus-live's (eval_report.py's golden test checks it).
	{"quarkus-live-engine", "factory-live-2026-12-01-engine.jsonl", liveFactoryNow},
}

const evalReportFixtureDir = "../../../../tools/evaluation/fixtures/eval-report"

func TestEvalReportFixtures(t *testing.T) {
	update := os.Getenv("AI_SDLC_UPDATE_EVAL_FIXTURES") == "1"
	for _, fixture := range evalReportFixtures {
		file, err := os.Open(filepath.Join("../../components/flow-console/fixtures", fixture.source))
		if err != nil {
			t.Fatal(err)
		}
		all, err := LoadFixture(file)
		file.Close()
		if err != nil {
			t.Fatal(err)
		}
		var events = all[:0:0]
		for _, e := range all {
			if !e.Time.After(fixture.now) {
				events = append(events, e)
			}
		}
		for kind, doc := range map[string]any{
			"factory": Factory(events, Status{Source: "fixture"}, fixture.now),
			"work":    Work(events),
		} {
			want, err := json.MarshalIndent(doc, "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			want = append(want, '\n')
			path := filepath.Join(evalReportFixtureDir, fixture.name+"-"+kind+".json")
			if update {
				if err := os.WriteFile(path, want, 0o644); err != nil {
					t.Fatal(err)
				}
				continue
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, want) {
				t.Errorf("%s drifted from the console's %s document; rerun with AI_SDLC_UPDATE_EVAL_FIXTURES=1 and regenerate the eval_report golden files", path, kind)
			}
		}
	}
}
