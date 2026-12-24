package enginetelemetry

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"
)

func validRun(t *testing.T, edit func(*Summary)) Run {
	t.Helper()
	s, err := Parse(validLine(t))
	if err != nil {
		t.Fatal(err)
	}
	if edit != nil {
		edit(&s)
	}
	code := s.ExitCode
	return Run{Status: StatusValid, ObservedExit: &code, ElapsedMs: 5000, Summary: &s}
}

func TestRecordRoundTripsAndRefusesInconsistentRuns(t *testing.T) {
	var r Record
	r.Add(validRun(t, nil))
	r.Add(Run{Status: StatusTampered, Reason: ReasonMultiple, ElapsedMs: 3})
	r.Add(Run{Status: StatusUnavailable, Reason: ReasonNoLine})
	raw, err := r.Encode()
	if err != nil {
		t.Fatal(err)
	}
	back, err := DecodeRecord(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(back.Runs) != 3 || back.Runs[0].Summary == nil || back.Runs[0].Summary.Tools.ByTool["edit_file"].OK != 1 || back.Runs[1].Reason != ReasonMultiple {
		t.Fatalf("round trip lost data: %+v", back)
	}
	again, _ := back.Encode()
	if !bytes.Equal(raw, again) {
		t.Fatal("encoding is not canonical")
	}
	var doc map[string]any
	_ = json.Unmarshal(raw, &doc)
	tamper := func(edit func(map[string]any)) []byte {
		var d map[string]any
		_ = json.Unmarshal(raw, &d)
		edit(d)
		out, _ := json.Marshal(d)
		return out
	}
	run := func(d map[string]any, i int) map[string]any { return d["runs"].([]any)[i].(map[string]any) }
	refusals := map[string][]byte{
		"version":            tamper(func(d map[string]any) { d["version"] = "v0" }),
		"extra member":       tamper(func(d map[string]any) { d["note"] = "x" }),
		"valid with reason":  tamper(func(d map[string]any) { run(d, 0)["reason"] = ReasonInvalid }),
		"valid exit forged":  tamper(func(d map[string]any) { run(d, 0)["observedExit"] = 1 }),
		"valid exit unknown": tamper(func(d map[string]any) { run(d, 0)["observedExit"] = nil }),
		"valid clock forged": tamper(func(d map[string]any) {
			run(d, 0)["elapsedMs"] = 1
			run(d, 0)["summary"].(map[string]any)["timing"].(map[string]any)["runMs"] = 1002
		}),
		"valid counts forged": tamper(func(d map[string]any) {
			run(d, 0)["summary"].(map[string]any)["tools"].(map[string]any)["ok"] = 1_000_000_000_000_000
		}),
		"valid failed model calls forged": tamper(func(d map[string]any) {
			run(d, 0)["summary"].(map[string]any)["failedSteps"] = 99
		}),
		"negative clock":     tamper(func(d map[string]any) { run(d, 2)["elapsedMs"] = -1 }),
		"valid no summary":   tamper(func(d map[string]any) { run(d, 0)["summary"] = nil }),
		"summary invalid":    tamper(func(d map[string]any) { run(d, 0)["summary"].(map[string]any)["exitKind"] = "x" }),
		"tampered summary":   tamper(func(d map[string]any) { run(d, 1)["summary"] = run(d, 0)["summary"] }),
		"tampered reason":    tamper(func(d map[string]any) { run(d, 1)["reason"] = ReasonNoLine }),
		"unavailable reason": tamper(func(d map[string]any) { run(d, 2)["reason"] = ReasonHeldOpen }),
		"status":             tamper(func(d map[string]any) { run(d, 2)["status"] = "ok" }),
		"run extra member":   tamper(func(d map[string]any) { run(d, 2)["path"] = "/x" }),
		"too many runs": tamper(func(d map[string]any) {
			runs := d["runs"].([]any)
			for len(runs) <= MaxRuns {
				runs = append(runs, runs[2])
			}
			d["runs"] = runs
		}),
		"negative dropped": tamper(func(d map[string]any) { d["runsDropped"] = -1 }),
		"duplicate member": bytes.Replace(raw, []byte(`"runsDropped":0`), []byte(`"runsDropped":0,"runsDropped":1`), 1),
		"empty":            {},
		"oversize":         append(raw, bytes.Repeat([]byte(" "), MaxRecordBytes)...),
	}
	for name, encoded := range refusals {
		if _, err := DecodeRecord(encoded); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	bad := Record{Runs: []Run{{Status: StatusValid}}}
	if _, err := bad.Encode(); err == nil {
		t.Fatal("encoded an inconsistent run")
	}
	negative := Record{Runs: []Run{{Status: StatusUnavailable, Reason: ReasonNoLine, ElapsedMs: -1}}}
	if _, err := negative.Encode(); err == nil {
		t.Fatal("encoded a negative clock")
	}
}

func TestRecordKeepsAtMostMaxRunsAndTheLargestFits(t *testing.T) {
	big := validRun(t, func(s *Summary) {
		for len(s.Steps) < MaxSteps {
			s.Steps = append(s.Steps, Step{PromptTokens: maxCount, CompletionTokens: maxCount, CachedTokens: maxCount, RequestBytes: maxCount, ModelWaitMs: 1, ToolCalls: maxCount})
		}
	})
	var r Record
	for i := 0; i < MaxRuns+3; i++ {
		r.Add(big)
	}
	if len(r.Runs) != MaxRuns || r.RunsDropped != 3 {
		t.Fatalf("kept %d, dropped %d", len(r.Runs), r.RunsDropped)
	}
	raw, err := r.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > MaxRecordBytes {
		t.Fatal("record beyond its bound")
	}
	if m := Summarize(r, "none"); m.Status != AttemptPartial || m.Reason != ReasonRunsDropped || m.Runs != MaxRuns+3 || m.Agreement != BudgetUnknown || m.ExitKind != "" {
		t.Fatalf("dropped runs must make the attempt partial without terminal facts: %+v", m)
	}
}

func TestSummarizeLabelsTheAttemptAndComparesTheBudget(t *testing.T) {
	budget := func(code int, kind string) Run {
		return validRun(t, func(s *Summary) { s.ExitCode, s.ExitKind, s.BudgetKind = code, "budget_exceeded", kind })
	}
	mcp := validRun(t, func(s *Summary) { s.Tools.ByTool["_mcp"] = ToolCounts{OK: 2, Error: 1, Refused: 1} })
	tampered := Run{Status: StatusTampered, Reason: ReasonExitMismatch}
	missing := Run{Status: StatusUnavailable, Reason: ReasonNoLine}
	cases := []struct {
		name      string
		runs      []Run
		launcher  string
		status    string
		reason    string
		agreement string
	}{
		{"valid clean exit", []Run{validRun(t, nil)}, "none", AttemptValid, "", BudgetAgree},
		{"steps agree", []Run{budget(22, "steps")}, "steps", AttemptValid, "", BudgetAgree},
		{"seconds disagree", []Run{budget(22, "seconds")}, "steps", AttemptValid, "", BudgetDisagree},
		{"tokens never agree", []Run{budget(22, "tokens")}, "seconds", AttemptValid, "", BudgetDisagree},
		{"unrecorded budget is unknown", []Run{budget(22, "none")}, "steps", AttemptValid, "", BudgetUnknown},
		{"launcher budget on a clean report", []Run{validRun(t, nil)}, "seconds", AttemptValid, "", BudgetDisagree},
		{"bad launcher kind is none", []Run{validRun(t, nil)}, "tokens", AttemptValid, "", BudgetAgree},
		{"last run missing", []Run{validRun(t, nil), missing}, "steps", AttemptPartial, ReasonNoLine, BudgetUnknown},
		{"first run missing", []Run{missing, mcp}, "none", AttemptPartial, ReasonNoLine, BudgetAgree},
		{"any tampered", []Run{validRun(t, nil), tampered}, "none", AttemptTampered, ReasonExitMismatch, BudgetUnknown},
		{"tampered before a valid last run", []Run{tampered, budget(22, "steps")}, "steps", AttemptTampered, ReasonExitMismatch, BudgetAgree},
		{"only missing", []Run{missing}, "none", AttemptUnavailable, ReasonNoLine, BudgetUnknown},
		{"no run", nil, "none", AttemptUnavailable, ReasonNotStarted, BudgetUnknown},
	}
	for _, tc := range cases {
		m := Summarize(Record{Version: RecordVersion, Runs: tc.runs}, tc.launcher)
		if m.Status != tc.status || m.Reason != tc.reason || m.Agreement != tc.agreement {
			t.Errorf("%s: got %s/%q/%s", tc.name, m.Status, m.Reason, m.Agreement)
		}
	}
	m := Summarize(Record{Runs: []Run{validRun(t, nil), mcp, missing}}, "none")
	if m.ValidRuns != 2 || m.Runs != 3 || m.ModelCalls != 8 || m.PromptTokens != 21400 || m.ToolCalls != 10 || m.MCPCalls != 4 || m.ByTool["edit_file"].OK != 2 || m.Rewrites["1"] != 2 || m.MaxRequestBytes != 38890 || m.FilesWritten != 2 || m.EngineRevision != "2777669e0cfb7af5af68b94c2d8c8848a596cf68" || m.EngineVersion != "0.4.2" {
		t.Fatalf("totals: %+v", m)
	}
	if got := strings.Join(m.SortedTools(), ","); got != "_mcp,edit_file,list_dir,read_file,run_shell,write_file" {
		t.Fatal(got)
	}
	if sat(maxCount, 1) != maxCount || sat(1, 2) != 3 {
		t.Fatal("saturation")
	}
}

func TestWriteRecordReplacesPlantedEntriesAndReadRecordRefusesSpecialFiles(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "run"), 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The generation planted a symlink where the record goes.
	if err := os.Symlink(target, filepath.Join(dir, "run", RecordFile)); err != nil {
		t.Fatal(err)
	}
	var r Record
	r.Add(validRun(t, nil))
	if err := WriteRecord(dir, r); err != nil {
		t.Fatal(err)
	}
	if kept, _ := os.ReadFile(target); string(kept) != "keep" {
		t.Fatal("the write followed a planted symlink")
	}
	back, err := ReadRecord(dir)
	if err != nil || len(back.Runs) != 1 || back.Runs[0].Status != StatusValid {
		t.Fatal("record not read back", err)
	}
	path := filepath.Join(dir, "run", RecordFile)
	os.Remove(path)
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadRecord(dir); err == nil {
		t.Fatal("read through a symlink")
	}
	os.Remove(path)
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := ReadRecord(dir); err == nil || time.Since(start) > time.Second {
		t.Fatal("read a FIFO, or blocked on it")
	}
	os.Remove(path)
	if err := os.WriteFile(path, []byte(`{"version":"ai-sdlc.engine-telemetry/v1","runs":[],"runsDropped":0}`+strings.Repeat(" ", MaxRecordBytes)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadRecord(dir); err == nil {
		t.Fatal("read an oversize record")
	}
	runLink := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(runLink, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "run"), filepath.Join(runLink, "run")); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadRecord(runLink); err == nil {
		t.Fatal("read through a symlinked run directory")
	}
	if err := WriteRecord(runLink, r); err == nil {
		t.Fatal("wrote through a symlinked run directory")
	}
}

// The engine identity is the latest valid run's, both fields together, even
// when that run reported none; the reason is that of the run whose status
// the attempt takes.
func TestSummarizeTakesIdentityAndReasonFromTheDecidingRun(t *testing.T) {
	anonymous := validRun(t, func(s *Summary) { s.Engine.Version, s.Engine.Revision = nil, nil })
	if m := Summarize(Record{Runs: []Run{validRun(t, nil), anonymous}}, "none"); m.EngineVersion != "" || m.EngineRevision != "" {
		t.Fatalf("identity kept from an earlier run: %q %q", m.EngineVersion, m.EngineRevision)
	}
	missing := Run{Status: StatusUnavailable, Reason: ReasonNoLine}
	forged := Run{Status: StatusTampered, Reason: ReasonInvalid}
	if m := Summarize(Record{Runs: []Run{missing, forged}}, "none"); m.Status != AttemptTampered || m.Reason != ReasonInvalid {
		t.Fatalf("got %s/%s", m.Status, m.Reason)
	}
	held := Run{Status: StatusTampered, Reason: ReasonHeldOpen}
	if m := Summarize(Record{Runs: []Run{forged, held}}, "none"); m.Status != AttemptTampered || m.Reason != ReasonInvalid {
		t.Fatalf("the first tampered run's reason must win: %s/%s", m.Status, m.Reason)
	}
	if m := Summarize(Record{Runs: []Run{validRun(t, nil), missing}, RunsDropped: 2}, "none"); m.Status != AttemptPartial || m.Reason != ReasonNoLine {
		t.Fatalf("got %s/%s", m.Status, m.Reason)
	}
}

// Runs with distinct tool names merge into at most MaxTools names, the rest
// folded into _other, with every count kept.
func TestSummarizeFoldsTheMergedToolsToTheBound(t *testing.T) {
	var r Record
	var want int64
	for run := 0; run < MaxRuns; run++ {
		r.Add(validRun(t, func(s *Summary) {
			s.Tools.ByTool = map[string]ToolCounts{"_mcp": {OK: 1}}
			for i := 0; len(s.Tools.ByTool) < MaxTools; i++ {
				s.Tools.ByTool[fmt.Sprintf("t%d_%060d", run, i)] = ToolCounts{OK: 1, Error: 1, Refused: 1}
			}
		}))
		want += 1 + 3*(MaxTools-1)
	}
	m := Summarize(r, "none")
	if len(m.ByTool) != MaxTools || m.MCPCalls != MaxRuns {
		t.Fatalf("%d names, %d mcp", len(m.ByTool), m.MCPCalls)
	}
	var got int64
	for name, c := range m.ByTool {
		if !ToolNameAllowed(name) {
			t.Fatal("name", name)
		}
		got += c.OK + c.Error + c.Refused
	}
	raw, _ := json.Marshal(m.ByTool)
	if got != want || m.ByTool["_other"].OK == 0 || len(raw) > 16384 {
		t.Fatalf("counts %d want %d, %d bytes", got, want, len(raw))
	}
	if again := Summarize(r, "none"); !reflect.DeepEqual(again.ByTool, m.ByTool) {
		t.Fatal("folding is not deterministic")
	}
}
