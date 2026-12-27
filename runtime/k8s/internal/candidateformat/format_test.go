package candidateformat

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/platform/metrics"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

const sha = "0123456789abcdef0123456789abcdef01234567"

func manifest() project.Manifest {
	return project.Manifest{Version: project.ManifestVersion, Repository: "example/service", BaseBranch: "main",
		Verification: &project.Verification{Image: "registry.example/maven@sha256:" + strings.Repeat("a", 64),
			Command: []string{"mvn", "-o", "verify"}, TimeoutSeconds: 300, CPU: "2", Memory: "2Gi", EphemeralStorage: "1Gi",
			Network: "none", Result: project.Result{ExitCode: true}, Repeat: 1, TestGlobs: []string{"src/test/**"},
			HarnessGlobs: []string{"pom.xml", "src/main/java/generated/**"},
			Format:       &project.Format{Command: []string{"mvn", "-o", "spotless:apply"}, TimeoutSeconds: 60}},
		Publication: project.Publication{Allow: []string{"src/main/java/**", "src/test/java/**"},
			MaxChangedFiles: 4, MaxChangedBytes: 4096, MaxFileBytes: 2048},
		Merge: project.Merge{RulesetID: 1, Required: []project.Check{{Context: "ci", AppID: 1}}, StrictChecks: true, ResolveThreads: true}}
}

func bundle(files map[string]string) workspacebundle.Bundle {
	b := workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: sha}
	for _, path := range []string{"README.md", "pom.xml", "src/main/java/App.java", "src/main/java/Other.java", "src/main/java/generated/Gen.java", "src/test/java/AppTest.java", "docs/guide.md"} {
		if data, ok := files[path]; ok {
			if data != "" {
				b.Files = append(b.Files, workspacebundle.File{Path: path, Mode: 0644, Data: []byte(data)})
			}
		}
	}
	return b
}

var base = map[string]string{"README.md": "readme\n", "pom.xml": "<project/>\n", "src/main/java/App.java": "class App {}\n",
	"src/main/java/Other.java": "class Other {}\n", "src/main/java/generated/Gen.java": "class Gen {}\n", "src/test/java/AppTest.java": "class AppTest {}\n",
	"docs/guide.md": "guide\n"}

func with(changes map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range base {
		out[k] = v
	}
	for k, v := range changes {
		out[k] = v
	}
	return out
}

func ok(changes ...Change) Result {
	if changes == nil {
		changes = []Change{}
	}
	return Result{Version: ResultVersion, Idempotent: true, Removed: []string{}, Changes: changes}
}

func digest(b workspacebundle.Bundle) string { d, _ := b.TreeDigest(); return d }

func TestApplyFormatsOnlyTheCandidatesFilesAndBindsTheFormattedTree(t *testing.T) {
	source := bundle(base)
	exported := bundle(with(map[string]string{"src/main/java/App.java": "class App {  void run(){} }\n", "src/test/java/AppTest.java": "class AppTest {  }\n"}))
	r := ok(Change{Path: "src/main/java/App.java", Data: []byte("class App {\n  void run() {}\n}\n")},
		Change{Path: "src/test/java/AppTest.java", Data: []byte("class AppTest {}\n")})
	formatted, e := Apply(manifest(), source, exported, r)
	if e.Outcome != Applied || e.Reason != "" || e.InputTreeSHA256 != digest(exported) || e.OutputTreeSHA256 != digest(formatted) || e.Files != 2 {
		t.Fatalf("evidence %+v", e)
	}
	if len(e.Paths) != 2 || e.Paths[0] != "src/main/java/App.java" {
		t.Fatalf("paths %+v", e.Paths)
	}
	// The digest chain: the delta built from the formatted tree applies to
	// the base and binds exactly the formatted tree, which is what
	// verification, review and publication reconstruct.
	d, err := candidate.Build(source, formatted)
	if err != nil {
		t.Fatal(err)
	}
	rebuilt, err := candidate.Apply(source, d)
	if err != nil || digest(rebuilt) != e.OutputTreeSHA256 || d.CandidateTreeSHA256 != e.OutputTreeSHA256 {
		t.Fatal("formatted tree is not the captured tree", err)
	}
	// The formatter's test-file change equals the base: it drops from the delta.
	if len(d.Changes) != 1 || d.Changes[0].Path != "src/main/java/App.java" {
		t.Fatalf("delta %+v", d.Changes)
	}
	if raw := e.Encode(); raw == nil {
		t.Fatal("evidence not encodable")
	} else if back, err := DecodeEvidence(raw); err != nil || back.OutputTreeSHA256 != e.OutputTreeSHA256 {
		t.Fatal("evidence round trip", err)
	}
	// Idempotence: the step applied to its own output with an empty result
	// changes nothing.
	again, e2 := Apply(manifest(), source, formatted, ok())
	if e2.Outcome != Unchanged || digest(again) != digest(formatted) || e2.InputTreeSHA256 != e2.OutputTreeSHA256 {
		t.Fatalf("not idempotent %+v", e2)
	}
	// So does a result that only repeats the formatted bytes.
	again, e2 = Apply(manifest(), source, formatted, r)
	if e2.Outcome != Unchanged || digest(again) != digest(formatted) {
		t.Fatalf("repeated result changed the tree %+v", e2)
	}
}

func TestApplyKeepsTheCandidateUnformattedWithADiagnostic(t *testing.T) {
	source := bundle(base)
	exported := bundle(with(map[string]string{"src/main/java/App.java": "class App {  }\n", "src/main/java/generated/Gen.java": "class Gen { }\n",
		"docs/guide.md": "guide  \n", "pom.xml": "<project> </project>\n"}))
	fixed := func(path string) Change { return Change{Path: path, Data: []byte("formatted\n")} }
	for name, tc := range map[string]struct {
		r       Result
		outcome string
		reason  string
	}{
		"formatter exit":    {Result{Version: ResultVersion, ExitCode: 1, Removed: []string{}, Changes: []Change{}}, Failed, ReasonExit},
		"formatter timeout": {Result{Version: ResultVersion, ExitCode: 124, TimedOut: true, Removed: []string{}, Changes: []Change{}}, Failed, ReasonTimeout},
		// Results that are no verdict on the candidate (issue #1831): the
		// runner's own observation (Cause) decides first, then only a shell
		// wrapper's conventions (126/127 cannot execute / not found, 129-192
		// a child killed by a signal). Any other exit of the command's own,
		// 125, 128, 200 or 124 without the runner's timeout, is a verdict.
		"runner not found":     {Result{Version: ResultVersion, ExitCode: 127, Cause: CauseUnavailable, Removed: []string{}, Changes: []Change{}}, Skipped, SkipFormatterUnavailable},
		"runner not started":   {Result{Version: ResultVersion, ExitCode: 125, Cause: CauseUnavailable, Removed: []string{}, Changes: []Change{}}, Skipped, SkipFormatterUnavailable},
		"runner signal":        {Result{Version: ResultVersion, ExitCode: 125, Cause: CauseSignal, Removed: []string{}, Changes: []Change{}}, Skipped, SkipInfrastructure},
		"shell signal 129":     {Result{Version: ResultVersion, ExitCode: 129, Removed: []string{}, Changes: []Change{}}, Skipped, SkipInfrastructure},
		"shell oom 137":        {Result{Version: ResultVersion, ExitCode: 137, Removed: []string{}, Changes: []Change{}}, Skipped, SkipInfrastructure},
		"shell signal 192":     {Result{Version: ResultVersion, ExitCode: 192, Removed: []string{}, Changes: []Change{}}, Skipped, SkipInfrastructure},
		"shell cannot execute": {Result{Version: ResultVersion, ExitCode: 126, Removed: []string{}, Changes: []Change{}}, Skipped, SkipFormatterUnavailable},
		"shell not found":      {Result{Version: ResultVersion, ExitCode: 127, Removed: []string{}, Changes: []Change{}}, Skipped, SkipFormatterUnavailable},
		"own exit 125":         {Result{Version: ResultVersion, ExitCode: 125, Removed: []string{}, Changes: []Change{}}, Failed, ReasonExit},
		"own exit 128":         {Result{Version: ResultVersion, ExitCode: 128, Removed: []string{}, Changes: []Change{}}, Failed, ReasonExit},
		"own exit 193":         {Result{Version: ResultVersion, ExitCode: 193, Removed: []string{}, Changes: []Change{}}, Failed, ReasonExit},
		"own exit 200":         {Result{Version: ResultVersion, ExitCode: 200, Removed: []string{}, Changes: []Change{}}, Failed, ReasonExit},
		"own exit 124":         {Result{Version: ResultVersion, ExitCode: 124, Removed: []string{}, Changes: []Change{}}, Failed, ReasonExit},
		"own exit 123":         {Result{Version: ResultVersion, ExitCode: 123, Removed: []string{}, Changes: []Change{}}, Failed, ReasonExit},
		"invalid result":       {Result{}, Failed, ReasonResult},
		"not idempotent":       {Result{Version: ResultVersion, Removed: []string{}, Changes: []Change{fixed("src/main/java/App.java")}}, Refused, ReasonNotIdempotent},
		"removed file":         {Result{Version: ResultVersion, Idempotent: true, Removed: []string{"src/main/java/App.java"}, Changes: []Change{}}, Refused, ReasonRemovedFile},
		"truncated":            {Result{Version: ResultVersion, Idempotent: true, Truncated: true, Removed: []string{}, Changes: []Change{}}, Refused, ReasonTruncated},
		"unknown path":         {ok(fixed("src/main/java/New.java")), Refused, ReasonUnknownPath},
		"untouched file":       {ok(fixed("src/main/java/App.java"), fixed("src/main/java/Other.java")), Refused, ReasonUntouchedPath},
		"harness file":         {ok(fixed("pom.xml")), Refused, ReasonHarness},
		"harness glob":         {ok(fixed("src/main/java/generated/Gen.java")), Refused, ReasonHarness},
		"publication scope":    {ok(fixed("docs/guide.md")), Refused, ReasonPublication},
		"publication limit":    {ok(Change{Path: "src/main/java/App.java", Data: bytes.Repeat([]byte("x"), 4000)}), Refused, ReasonLimits},
		"binary content":       {ok(Change{Path: "src/main/java/App.java", Data: []byte("a\x00b")}), Refused, ReasonLimits},
	} {
		tree, e := Apply(manifest(), source, exported, tc.r)
		if e.Outcome != tc.outcome || e.Reason != tc.reason || digest(tree) != digest(exported) || e.OutputTreeSHA256 != digest(exported) || e.InputTreeSHA256 != e.OutputTreeSHA256 {
			t.Fatalf("%s: %+v", name, e)
		}
		if e.Encode() == nil {
			t.Fatalf("%s: evidence not encodable %+v", name, e)
		}
	}
}

func TestApplyRefusesPathsOutsideFormatPathsAndARevertedCandidate(t *testing.T) {
	m := manifest()
	m.Verification.Format.Paths = []string{"src/main/java/**"}
	source := bundle(base)
	exported := bundle(with(map[string]string{"src/test/java/AppTest.java": "class AppTest { }\n"}))
	if _, e := Apply(m, source, exported, ok(Change{Path: "src/test/java/AppTest.java", Data: []byte("x\n")})); e.Outcome != Refused || e.Reason != ReasonOutsidePaths {
		t.Fatalf("outside paths %+v", e)
	}
	// A candidate whose only change the formatter undoes would be the base
	// tree: capture would refuse it as no change, so it stays unformatted.
	if _, e := Apply(manifest(), source, exported, ok(Change{Path: "src/test/java/AppTest.java", Data: []byte(base["src/test/java/AppTest.java"])})); e.Outcome != Refused || e.Reason != ReasonRevertsChange {
		t.Fatalf("reverted %+v", e)
	}
	// Without a format section nothing is applied.
	m = manifest()
	m.Verification.Format = nil
	if tree, e := Apply(m, source, exported, ok()); e.Outcome != Skipped || digest(tree) != digest(exported) {
		t.Fatalf("no format section %+v", e)
	}
}

func TestParseResultIsStrictAndBounded(t *testing.T) {
	good := ok(Change{Path: "src/main/java/App.java", Data: []byte("x")})
	if r, err := ParseResult(good.Encode()); err != nil || len(r.Changes) != 1 {
		t.Fatal("valid result refused", err)
	}
	for name, raw := range map[string]string{
		"empty":           "",
		"unknown field":   strings.Replace(string(good.Encode()), `"version"`, `"extra":1,"version"`, 1),
		"wrong version":   strings.Replace(string(good.Encode()), ResultVersion, "v0", 1),
		"null changes":    strings.Replace(string(good.Encode()), `"changes":[`, `"changes":null,"x":[`, 1),
		"bad path":        strings.Replace(string(good.Encode()), "src/main/java/App.java", "../App.java", 1),
		"negative exit":   strings.Replace(string(good.Encode()), `"exitCode":0`, `"exitCode":-1`, 1),
		"duplicate field": strings.Replace(string(good.Encode()), `"exitCode":0`, `"exitCode":0,"exitCode":1`, 1),
		"unknown cause":   strings.Replace(string(good.Encode()), `"truncated":false`, `"truncated":false,"cause":"oom"`, 1),
	} {
		if _, err := ParseResult([]byte(raw)); err == nil {
			t.Fatal("accepted", name)
		}
	}
	// The cause is optional and closed; a result without one stays as
	// before.
	for _, cause := range []string{CauseUnavailable, CauseSignal} {
		r := Result{Version: ResultVersion, ExitCode: 125, Cause: cause, Removed: []string{}, Changes: []Change{}}
		if got, err := ParseResult(r.Encode()); err != nil || got.Cause != cause {
			t.Fatal("cause refused", cause, err)
		}
	}
	if strings.Contains(string(good.Encode()), "cause") {
		t.Fatal("an empty cause is encoded")
	}
	dup := ok(Change{Path: "a.java", Data: []byte("x")}, Change{Path: "a.java", Data: []byte("y")})
	if _, err := ParseResult(dup.Encode()); err == nil {
		t.Fatal("duplicate path accepted")
	}
	big := ok(Change{Path: "a.java", Data: bytes.Repeat([]byte("x"), MaxFileBytes+1)})
	if _, err := ParseResult(big.Encode()); err == nil {
		t.Fatal("oversized file accepted")
	}
}

func TestEvidenceRejectsInconsistentRecords(t *testing.T) {
	d := strings.Repeat("a", 64)
	for name, e := range map[string]Evidence{
		"applied same tree":   {Version: EvidenceVersion, Outcome: Applied, InputTreeSHA256: d, OutputTreeSHA256: d},
		"refused other tree":  {Version: EvidenceVersion, Outcome: Refused, Reason: ReasonHarness, InputTreeSHA256: d, OutputTreeSHA256: strings.Repeat("b", 64)},
		"unknown reason":      {Version: EvidenceVersion, Outcome: Failed, Reason: "other", InputTreeSHA256: d, OutputTreeSHA256: d},
		"reason on unchanged": {Version: EvidenceVersion, Outcome: Unchanged, Reason: ReasonExit, InputTreeSHA256: d, OutputTreeSHA256: d},
		"unsorted paths":      {Version: EvidenceVersion, Outcome: Refused, Reason: ReasonHarness, InputTreeSHA256: d, OutputTreeSHA256: d, Files: 2, Paths: []string{"b", "a"}},
		"files below paths":   {Version: EvidenceVersion, Outcome: Refused, Reason: ReasonHarness, InputTreeSHA256: d, OutputTreeSHA256: d, Files: 0, Paths: []string{"a"}},
	} {
		if e.Encode() != nil {
			t.Fatal("encoded", name)
		}
	}
	if Skip(bundle(base), SkipTime).Encode() == nil {
		t.Fatal("skip evidence refused")
	}
}

func TestFormattedReplacesOnlyListedTrackedFiles(t *testing.T) {
	tree := bundle(base)
	out := Formatted(tree, []Change{{Path: "src/main/java/App.java", Data: []byte("y\n")}, {Path: "missing.java", Data: []byte("z")}})
	if len(out.Files) != len(tree.Files) || string(out.Files[2].Data) != "y\n" || string(tree.Files[2].Data) != base["src/main/java/App.java"] {
		t.Fatal("formatted copy", out.Files[2].Path)
	}
}

// Paths that escape to many bytes still leave an encodable diagnostic: the
// sample shrinks and the file count stays.
func TestEvidenceSampleFitsTheEncodedBound(t *testing.T) {
	var paths []string
	for i := 0; i < 6; i++ {
		seg := strings.Repeat("<", 200)
		paths = append(paths, string(rune('a'+i))+"/"+seg+"/"+seg+"/"+seg+"/"+seg)
	}
	for _, p := range paths {
		if !workspacebundle.ValidPath(p) {
			t.Fatal("fixture path", p)
		}
	}
	e := evidence(Refused, ReasonUntouchedPath, strings.Repeat("a", 64), strings.Repeat("a", 64), paths)
	raw := e.Encode()
	if raw == nil || len(raw) > MaxEvidenceBytes || e.Files != 6 || len(e.Paths) == 0 || len(e.Paths) == 6 || e.Reason != ReasonUntouchedPath {
		t.Fatal("evidence", len(raw), e.Files, len(e.Paths))
	}
}

// The capture counter's closed label sets name every outcome and reason
// (metrics.CandidateFormat), so no evidence is folded to "other".
func TestEveryOutcomeAndReasonIsACounterLabel(t *testing.T) {
	for outcome, rs := range reasons {
		if !slices.Contains(metrics.CandidateFormatOutcomes, outcome) {
			t.Fatal("outcome", outcome)
		}
		for reason := range rs {
			if reason == "" {
				reason = "none"
			}
			if !slices.Contains(metrics.CandidateFormatReasons, reason) {
				t.Fatal("reason", reason)
			}
		}
	}
}
