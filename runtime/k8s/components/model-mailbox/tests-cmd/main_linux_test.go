package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repositorytests"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

const testsPodUID = "11111111-1111-4111-8111-111111111111"

type testsPod struct {
	parent, scratch, uidPath, settings, source, tree string
}

func newTestsPod(t *testing.T, v project.Verification) testsPod {
	t.Helper()
	dir := t.TempDir()
	p := testsPod{parent: filepath.Join(dir, "workspaces"), scratch: filepath.Join(dir, "tmp"), uidPath: filepath.Join(dir, "uid"), settings: filepath.Join(dir, "verification.json"), source: strings.Repeat("a", 40)}
	for _, d := range []string{p.parent, p.scratch} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	b := workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: p.source, Files: []workspacebundle.File{{Path: "go.mod", Mode: 0o644, Data: []byte("module x\n")}}}
	if err := workspacebundle.Import(p.parent, b); err != nil {
		t.Fatal(err)
	}
	p.tree, _ = b.TreeDigest()
	raw, _ := json.Marshal(v)
	if err := os.WriteFile(p.settings, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.uidPath, []byte(testsPodUID+"\n"), 0o444); err != nil {
		t.Fatal(err)
	}
	return p
}

func (p testsPod) args() []string { return []string{p.settings, p.scratch, p.source, p.tree, "1"} }

func (p testsPod) ready(t *testing.T) {
	t.Helper()
	if err := repositorytests.PublishReady(p.parent, repositorytests.Ready{Version: repositorytests.ReadyVersion, PodUID: testsPodUID, SourceSHA: p.source, TreeSHA256: p.tree}); err != nil {
		t.Fatal(err)
	}
}

func settings() project.Verification {
	return project.Verification{Image: "registry.example/go@sha256:" + strings.Repeat("a", 64), Command: []string{"/bin/sh", "-c", "test -f go.mod && exit 7"},
		TimeoutSeconds: 30, CPU: "1", Memory: "1Gi", EphemeralStorage: "1Gi", Network: "none", Result: project.Result{ExitCode: true},
		Repeat: 1, TestGlobs: []string{"**/*_test.go"}}
}

func TestRepositoryTestsEntrypointWritesOneResultLine(t *testing.T) {
	p := newTestsPod(t, settings())
	p.ready(t)
	var out bytes.Buffer
	if err := runRepositoryTests(context.Background(), p.args(), &out, p.parent, p.uidPath); err != nil {
		t.Fatal(err)
	}
	line := strings.TrimSuffix(out.String(), "\n")
	if strings.Contains(line, "\n") {
		t.Fatal("more than one line", out.String())
	}
	if run, err := repositorytests.ParseRun([]byte(line)); err != nil || run.ExitCode != 7 {
		t.Fatal("the command must run inside the imported repository", run, err)
	}
	for _, bad := range [][]string{p.args()[:4], append(p.args()[:4], "0"), append(p.args()[:4], "4"), append(p.args()[:4], "2")} {
		if err := runRepositoryTests(context.Background(), bad, &bytes.Buffer{}, p.parent, p.uidPath); err == nil {
			t.Fatal("wrong arguments accepted", bad[4:])
		}
	}
}

func TestRepeatedRunsEachGetAFreshTree(t *testing.T) {
	v := settings()
	v.Repeat = 3
	// Each run sees the pristine tree and then dirties it.
	v.Command = []string{"/bin/sh", "-c", "test ! -e dirty && touch dirty && exit 5"}
	p := newTestsPod(t, v)
	p.ready(t)
	args := p.args()
	args[4] = "3"
	var out bytes.Buffer
	if err := runRepositoryTests(context.Background(), args, &out, p.parent, p.uidPath); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	if len(lines) != 3 {
		t.Fatal("one line per run", out.String())
	}
	for _, line := range lines {
		if run, err := repositorytests.ParseRun([]byte(line)); err != nil || run.ExitCode != 5 {
			t.Fatal("a run did not see a fresh tree", line, err)
		}
	}
}

// Issue #1303/#1314: a repetition the out-of-memory killer killed ends the
// repetitions. The pod writes that run's line alone, so Collect accepts the
// shorter set and the decision names the kill; the remaining repetitions
// never run. The command stands in for the kernel: it raises the cgroup's
// oom_kill counter (a file the test points the runner at) and exits 137.
func TestAKilledRepetitionEndsTheRepetitions(t *testing.T) {
	dir := t.TempDir()
	events, count := filepath.Join(dir, "memory.events"), filepath.Join(dir, "runs")
	if err := os.WriteFile(events, []byte("oom 0\noom_kill 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	saved := memoryEventsPath
	memoryEventsPath = events
	t.Cleanup(func() { memoryEventsPath = saved })
	v := settings()
	v.Repeat = 3
	v.Command = []string{"/bin/sh", "-c", "echo run >> " + count + " && n=$(sed -n 's/^oom_kill //p' " + events + ") && " +
		"printf 'oom 0\\noom_kill %d\\n' $((n + 1)) > " + events + " && exit 137"}
	p := newTestsPod(t, v)
	p.ready(t)
	args := p.args()
	args[4] = "3"
	var out bytes.Buffer
	if err := runRepositoryTests(context.Background(), args, &out, p.parent, p.uidPath); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	if len(lines) != 1 {
		t.Fatal("the repetitions went on after the killed one", out.String())
	}
	run, err := repositorytests.ParseRun([]byte(lines[0]))
	if err != nil || run.ExitCode != 137 || !run.OutOfMemory || run.InfrastructureKill() != repositorytests.VerificationOutOfMemory {
		t.Fatal("the killed run lost its mark", lines[0], err)
	}
	if raw, err := os.ReadFile(count); err != nil || string(raw) != "run\n" {
		t.Fatalf("repetitions run: %q %v", raw, err)
	}
	// The same failure without a kill (the counter does not grow) repeats
	// every time, one line per repetition.
	v.Command = []string{"/bin/sh", "-c", "echo run >> " + count + " && exit 137"}
	p = newTestsPod(t, v)
	p.ready(t)
	args = p.args()
	args[4] = "3"
	out.Reset()
	if err := os.Remove(count); err != nil {
		t.Fatal(err)
	}
	if err := runRepositoryTests(context.Background(), args, &out, p.parent, p.uidPath); err != nil {
		t.Fatal(err)
	}
	if lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n"); len(lines) != 3 {
		t.Fatal("one line per repetition without a kill", out.String())
	}
	if raw, err := os.ReadFile(count); err != nil || string(raw) != "run\nrun\nrun\n" {
		t.Fatalf("repetitions run without a kill: %q %v", raw, err)
	}
}

func TestRepositoryTestsEntrypointRefusesUnreviewedSettings(t *testing.T) {
	v := settings()
	v.Network = "default"
	p := newTestsPod(t, v)
	p.ready(t)
	if err := runRepositoryTests(context.Background(), p.args(), &bytes.Buffer{}, p.parent, p.uidPath); err == nil {
		t.Fatal("settings outside the reviewed rules accepted")
	}
}

func TestRepositoryTestsEntrypointRunsNothingBeforeTheMatchingMarker(t *testing.T) {
	v := settings()
	v.Command = []string{"/bin/sh", "-c", "touch ran"}
	p := newTestsPod(t, v)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := runRepositoryTests(ctx, p.args(), &bytes.Buffer{}, p.parent, p.uidPath); err == nil {
		t.Fatal("ran without a ready marker")
	}
	p.ready(t)
	wrong := p.args()
	wrong[3] = strings.Repeat("d", 64)
	ctx2, cancel2 := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel2()
	if err := runRepositoryTests(ctx2, wrong, &bytes.Buffer{}, p.parent, p.uidPath); err == nil {
		t.Fatal("ran for another tree")
	}
	if err := os.WriteFile(filepath.Join(p.parent, "repository", "planted"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := runRepositoryTests(context.Background(), p.args(), &bytes.Buffer{}, p.parent, p.uidPath); err == nil {
		t.Fatal("ran on a tree that no longer matches")
	}
	if _, err := os.Stat(filepath.Join(p.parent, "repository", "ran")); err == nil {
		t.Fatal("repository code ran before every check passed")
	}
}

func TestInstallRunnerCopiesOnceAndExecutable(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "component")
	if err := installRunner([]string{dest}, self); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(dest)
	if err != nil || info.Mode().Perm() != 0o555 {
		t.Fatal("runner mode", info, err)
	}
	if installRunner([]string{dest}, self) == nil {
		t.Fatal("an existing runner was replaced")
	}
	for _, bad := range [][]string{{}, {"relative"}, {"/a/../b"}, {dest, dest}} {
		if installRunner(bad, self) == nil {
			t.Fatal("accepted", bad)
		}
	}
}

func TestPodIdentityMustBeSmallAndPresent(t *testing.T) {
	dir := t.TempDir()
	if _, err := readUID(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("missing identity accepted")
	}
	big := filepath.Join(dir, "uid")
	if err := os.WriteFile(big, []byte(strings.Repeat("a", 129)), 0o444); err != nil {
		t.Fatal(err)
	}
	if _, err := readUID(big); err == nil {
		t.Fatal("oversized identity accepted")
	}
}

func TestAnalysisRunsOnAPristineTreeAndReportsOnTheFirstLine(t *testing.T) {
	v := settings()
	v.Repeat = 2
	// Each test run dirties its tree and plants files where an analysis copy
	// used to live; the first analysis command must still see a pristine
	// tree, and the second always fails.
	v.Command = []string{"/bin/sh", "-c", `test ! -e dirty && touch dirty && mkdir -p "$TMPDIR/.runs/analysis/repository" && touch "$TMPDIR/.runs/analysis/repository/dirty" && exit 5`}
	v.Analysis = &project.Analysis{Commands: [][]string{
		{"/bin/sh", "-c", "test -f go.mod && test ! -e dirty && touch dirty"},
		{"/bin/sh", "-c", "exit 3"},
	}, TimeoutSeconds: 30}
	p := newTestsPod(t, v)
	p.ready(t)
	args := append(p.args(), repositorytests.AnalyzeArgument)
	args[4] = "2"
	var out bytes.Buffer
	if err := runRepositoryTests(context.Background(), args, &out, p.parent, p.uidPath); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatal("one line per run", out.String())
	}
	for i, line := range lines {
		run, err := repositorytests.ParseRun([]byte(line))
		if err != nil || run.ExitCode != 5 {
			t.Fatal("a run did not see a fresh tree", line, err)
		}
		if want := []int{0, 3}; i == 0 && (len(run.Analysis) != 2 || run.Analysis[0] != want[0] || run.Analysis[1] != want[1]) {
			t.Fatal("analysis exit codes", line)
		}
		if i > 0 && run.Analysis != nil {
			t.Fatal("analysis reported on a repetition", line)
		}
	}
}

func TestAnalyzeArgumentRequiresAnalysisSettings(t *testing.T) {
	p := newTestsPod(t, settings())
	p.ready(t)
	for _, extra := range []string{repositorytests.AnalyzeArgument, "lint"} {
		if err := runRepositoryTests(context.Background(), append(p.args(), extra), &bytes.Buffer{}, p.parent, p.uidPath); err == nil {
			t.Fatal("accepted", extra)
		}
	}
	v := settings()
	v.Analysis = &project.Analysis{Commands: [][]string{{"/bin/sh", "-c", "exit 0"}}, TimeoutSeconds: 30}
	p = newTestsPod(t, v)
	p.ready(t)
	if err := runRepositoryTests(context.Background(), append(p.args(), "lint"), &bytes.Buffer{}, p.parent, p.uidPath); err == nil {
		t.Fatal("accepted an unknown argument")
	}
	// Without the argument (the cross run) analysis settings run no analysis.
	var out bytes.Buffer
	if err := runRepositoryTests(context.Background(), p.args(), &out, p.parent, p.uidPath); err != nil {
		t.Fatal(err)
	}
	if run, err := repositorytests.ParseRun(bytes.TrimSuffix(out.Bytes(), []byte("\n"))); err != nil || run.Analysis != nil {
		t.Fatal("analysis ran without the argument", out.String(), err)
	}
}

// An analyzer that runs repository code and tries to rewrite the original
// tree and every copy runs only after the tests finished: the test evidence
// is exactly what the tests produced on pristine trees.
func TestAnalysisCannotAlterTheTestEvidence(t *testing.T) {
	v := settings()
	v.Repeat = 3
	v.Command = []string{"/bin/sh", "-c", "test ! -e tampered && test ! -e dirty && touch dirty && exit 5"}
	tamper := `for d in "` + "%s" + `/repository" "$TMPDIR"/.runs/*/repository; do touch "$d/tampered"; echo broken > "$d/go.mod"; done`
	p := newTestsPod(t, v)
	v.Analysis = &project.Analysis{Commands: [][]string{{"/bin/sh", "-c", strings.Replace(tamper, "%s", p.parent, 1)}}, TimeoutSeconds: 30}
	raw, _ := json.Marshal(v)
	if err := os.WriteFile(p.settings, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	p.ready(t)
	args := append(p.args(), repositorytests.AnalyzeArgument)
	args[4] = "3"
	var out bytes.Buffer
	if err := runRepositoryTests(context.Background(), args, &out, p.parent, p.uidPath); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	if len(lines) != 3 {
		t.Fatal("one line per run", out.String())
	}
	for i, line := range lines {
		run, err := repositorytests.ParseRun([]byte(line))
		if err != nil || run.ExitCode != 5 {
			t.Fatal("test evidence changed by the analyzer", i, line, err)
		}
		if i == 0 && (len(run.Analysis) != 1 || run.Analysis[0] != 0) {
			t.Fatal("analysis result", line)
		}
	}
	// The analyzer did run, and did tamper with the trees, after the tests.
	if raw, err := os.ReadFile(filepath.Join(p.parent, "repository", "go.mod")); err != nil || string(raw) != "broken\n" {
		t.Fatal("the hostile analyzer did not run after the tests", string(raw), err)
	}
}

// With manifest services the runner waits for each loopback port after the
// tree is verified and before any repository code runs; a service that never
// listens stops the run with no result line.
func TestRepositoryTestsEntrypointWaitsForServices(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	service := project.Service{Name: "db", Image: "registry.example/postgres@sha256:" + strings.Repeat("b", 64), User: 999,
		Port: listener.Addr().(*net.TCPAddr).Port, ReadySeconds: 2, CPU: "500m", Memory: "512Mi", EphemeralStorage: "512Mi"}
	v := settings()
	v.Services = []project.Service{service}
	p := newTestsPod(t, v)
	p.ready(t)
	var out bytes.Buffer
	if err := runRepositoryTests(context.Background(), p.args(), &out, p.parent, p.uidPath); err != nil {
		t.Fatal("a ready service blocked the run", err)
	}
	if run, err := repositorytests.ParseRun(bytes.TrimSuffix(out.Bytes(), []byte("\n"))); err != nil || run.ExitCode != 7 {
		t.Fatal("the command must run once the services are ready", run, err)
	}
	listener.Close()
	silent := newTestsPod(t, v)
	silent.ready(t)
	out.Reset()
	marker := filepath.Join(silent.scratch, "ran")
	v.Command = []string{"/bin/sh", "-c", "touch " + marker}
	raw, _ := json.Marshal(v)
	if err := os.WriteFile(silent.settings, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runRepositoryTests(context.Background(), silent.args(), &out, silent.parent, silent.uidPath); err == nil || out.Len() != 0 {
		t.Fatal("a service that is not listening must stop the run without a result", err, out.String())
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("repository code ran before the services were ready")
	}
}

// Only the diagnose argument (the baseline and candidate pods) makes a failed
// run's line carry the output excerpt; the cross pod's line never does.
func TestDiagnoseArgumentAloneKeepsTheOutputExcerpt(t *testing.T) {
	v := settings()
	v.Command = []string{"/bin/sh", "-c", `echo "[ERROR] boom"; exit 7`}
	run := func(extra ...string) repositorytests.Run {
		t.Helper()
		p := newTestsPod(t, v)
		p.ready(t)
		var out bytes.Buffer
		if err := runRepositoryTests(context.Background(), append(p.args(), extra...), &out, p.parent, p.uidPath); err != nil {
			t.Fatal(extra, err)
		}
		r, err := repositorytests.ParseRun([]byte(strings.TrimSuffix(out.String(), "\n")))
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	if r := run(); r.ExitCode != 7 || r.Diagnostic != "" {
		t.Fatalf("without diagnose: %+v", r)
	}
	if r := run(repositorytests.DiagnoseArgument); r.Diagnostic != "[ERROR] boom" {
		t.Fatalf("with diagnose: %+v", r)
	}
	p := newTestsPod(t, v)
	p.ready(t)
	for _, bad := range [][]string{{repositorytests.DiagnoseArgument, repositorytests.DiagnoseArgument},
		{repositorytests.DiagnoseArgument, repositorytests.AnalyzeArgument}, {"diagnose=1"}} {
		if err := runRepositoryTests(context.Background(), append(p.args(), bad...), &bytes.Buffer{}, p.parent, p.uidPath); err == nil {
			t.Fatal("accepted", bad)
		}
	}
	v.Analysis = &project.Analysis{Commands: [][]string{{"/bin/sh", "-c", "exit 0"}}, TimeoutSeconds: 30}
	if r := run(repositorytests.AnalyzeArgument, repositorytests.DiagnoseArgument); r.Diagnostic != "[ERROR] boom" || len(r.Analysis) != 1 {
		t.Fatalf("analyze and diagnose: %+v", r)
	}
}

// The optional arguments come in one order, each at most once.
func TestRunFlagsOrderAndSummarize(t *testing.T) {
	base := []string{"settings", "scratch", "source", "tree", "1"}
	for _, tc := range []struct {
		flags                                []string
		analyze, diagnose, summarize, locate bool
		ok                                   bool
	}{
		{nil, false, false, false, false, true},
		{[]string{"diagnose", "summarize"}, false, true, true, false, true},
		{[]string{"analyze", "diagnose", "summarize"}, true, true, true, false, true},
		{[]string{"summarize"}, false, false, true, false, true},
		{[]string{"locate"}, false, false, false, true, true},
		{[]string{"summarize", "locate"}, false, false, true, true, true},
		{[]string{"analyze", "diagnose", "summarize", "locate"}, true, true, true, true, true},
		{[]string{"locate", "summarize"}, false, false, false, false, false},
		{[]string{"locate", "locate"}, false, false, false, false, false},
		{[]string{"summarize", "diagnose"}, false, false, false, false, false},
		{[]string{"summarize", "summarize"}, false, false, false, false, false},
		{[]string{"other"}, false, false, false, false, false},
	} {
		analyze, diagnose, summarize, locate, ok := runFlags(append(append([]string{}, base...), tc.flags...))
		if ok != tc.ok || (ok && (analyze != tc.analyze || diagnose != tc.diagnose || summarize != tc.summarize || locate != tc.locate)) {
			t.Fatal(tc.flags, analyze, diagnose, summarize, locate, ok)
		}
	}
}

// Each of the runner's own failures carries its enumerated code (issue 958),
// and only the code ever reaches the termination message file.
func TestRunnerFailuresCarryTheirCode(t *testing.T) {
	run := func(p testsPod, args []string, out io.Writer, timeout time.Duration) error {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		return runRepositoryTests(ctx, args, out, p.parent, p.uidPath)
	}
	want := func(name string, err error, code string) {
		t.Helper()
		if got := failureCode(err); got != code || repositorytests.RunnerFailureCode(repositorytests.TestsContainer, got) != code {
			t.Fatalf("%s: code %q, want %q (%v)", name, got, code, err)
		}
	}
	p := newTestsPod(t, settings())
	want("usage", run(p, p.args()[:4], &bytes.Buffer{}, time.Second), repositorytests.RunnerFailureUsage)
	unreviewed := settings()
	unreviewed.Network = "default"
	bad := newTestsPod(t, unreviewed)
	want("settings", run(bad, bad.args(), &bytes.Buffer{}, time.Second), repositorytests.RunnerFailureSettings)
	missing := newTestsPod(t, settings())
	missing.uidPath = filepath.Join(t.TempDir(), "missing")
	want("pod identity", run(missing, missing.args(), &bytes.Buffer{}, time.Second), repositorytests.RunnerFailurePodIdentity)
	want("not ready", run(p, p.args(), &bytes.Buffer{}, 200*time.Millisecond), repositorytests.RunnerFailureTreeNotReady)
	p.ready(t)
	if err := os.WriteFile(filepath.Join(p.parent, "repository", "planted"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	want("tree mismatch", run(p, p.args(), &bytes.Buffer{}, time.Second), repositorytests.RunnerFailureTreeMismatch)

	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()
	withService := settings()
	withService.Services = []project.Service{{Name: "db", Image: "registry.example/postgres@sha256:" + strings.Repeat("b", 64), User: 999,
		Port: port, ReadySeconds: 1, CPU: "500m", Memory: "512Mi", EphemeralStorage: "512Mi"}}
	services := newTestsPod(t, withService)
	services.ready(t)
	want("services", run(services, services.args(), &bytes.Buffer{}, 5*time.Second), repositorytests.RunnerFailureServicesNotReady)

	// A report the runner refuses is coded with the refusal's own reason
	// (issue 960) instead of run-error; its text stays on stderr.
	for command, code := range map[string]string{
		"printf 'not xml' > report.xml": repositorytests.RunnerFailureReportParse,
		"truncate -s " + strconv.Itoa(repositorytests.MaxReportStreamBytes+1) + " report.xml": repositorytests.RunnerFailureReportTooLarge,
		"mkdir report.xml":        repositorytests.RunnerFailureReportNotRegular,
		"ln -s go.mod report.xml": repositorytests.RunnerFailureReportPath,
		`printf '<testsuite><testcase name="a&#27;"/><testcase name="b"/></testsuite>' > report.xml`: repositorytests.RunnerFailureReportNameIllegal,
	} {
		report := settings()
		report.Command = []string{"/bin/sh", "-c", command}
		report.Result.JUnitPath = "report.xml"
		reported := newTestsPod(t, report)
		reported.ready(t)
		err = run(reported, reported.args(), &bytes.Buffer{}, 10*time.Second)
		want(command, err, code)
		if err.Error() == code {
			t.Fatal("refusal text replaced by its code")
		}
	}
	// Any other Runner error stays run-error.
	if got := failureCode(runnerFailureWrap(repositorytests.RunnerFailureRunError, errors.New("other"))); got != repositorytests.RunnerFailureRunError {
		t.Fatal("uncoded runner error", got)
	}
	// A Surefire report with escaped ANSI codes in its output and failure
	// message (issue 960) is a result, not a refusal.
	surefire := settings()
	surefire.Command = []string{"/bin/sh", "-c", `printf '<testsuite name="s"><testcase classname="C" name="ok"><system-out>&#27;[0mfine</system-out></testcase><testcase classname="C" name="bad"><failure message="&#27;[31mboom&#x1b;[0m">&#27;[0m</failure></testcase></testsuite>' > report.xml; exit 1`}
	surefire.Result.JUnitPath = "report.xml"
	escaped := newTestsPod(t, surefire)
	escaped.ready(t)
	var surefireOut bytes.Buffer
	if err := run(escaped, escaped.args(), &surefireOut, 10*time.Second); err != nil {
		t.Fatal("escaped control characters refused the report", err)
	}
	if result, err := repositorytests.ParseRun(bytes.TrimSuffix(surefireOut.Bytes(), []byte("\n"))); err != nil || result.ExitCode != 1 || len(result.Tests) != 2 {
		t.Fatal("surefire result", result, err)
	}

	// A run copy that cannot be written (the copies' directory is a file).
	repeated := settings()
	repeated.Repeat = 2
	copies := newTestsPod(t, repeated)
	copies.ready(t)
	if err := os.WriteFile(filepath.Join(copies.scratch, ".runs"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	copyArgs := copies.args()
	copyArgs[4] = "2"
	want("run copy", run(copies, copyArgs, &bytes.Buffer{}, 10*time.Second), repositorytests.RunnerFailureRunCopy)

	// An analysis copy that cannot be written: the test run replaced the
	// scratch directory with a file.
	analyzed := settings()
	analyzed.Analysis = &project.Analysis{Commands: [][]string{{"/bin/sh", "-c", "exit 0"}}, TimeoutSeconds: 30}
	analysis := newTestsPod(t, analyzed)
	analyzed.Command = []string{"/bin/sh", "-c", `rm -rf "` + analysis.scratch + `" && touch "` + analysis.scratch + `"`}
	raw, _ := json.Marshal(analyzed)
	if err := os.WriteFile(analysis.settings, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	analysis.ready(t)
	want("analysis copy", run(analysis, append(analysis.args(), repositorytests.AnalyzeArgument), &bytes.Buffer{}, 10*time.Second), repositorytests.RunnerFailureAnalysisCopy)

	ok := newTestsPod(t, settings())
	ok.ready(t)
	want("result write", run(ok, ok.args(), failingWriter{}, 10*time.Second), repositorytests.RunnerFailureResultWrite)

	// install: usage, an unreadable binary, an existing destination.
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	install := func(name string, err error, code string) {
		t.Helper()
		if got := failureCode(err); got != code || repositorytests.RunnerFailureCode(repositorytests.InstallRunnerContainer, got) != code {
			t.Fatalf("%s: code %q, want %q (%v)", name, got, code, err)
		}
	}
	dest := filepath.Join(t.TempDir(), "component")
	install("install usage", installRunner([]string{"relative"}, self), repositorytests.RunnerFailureUsage)
	install("install source", installRunner([]string{dest}, filepath.Join(t.TempDir(), "missing")), repositorytests.RunnerFailureInstallSource)
	if err := installRunner([]string{dest}, self); err != nil {
		t.Fatal(err)
	}
	install("install destination", installRunner([]string{dest}, self), repositorytests.RunnerFailureInstallDestination)

	// Uncoded errors (copy-toolchain refusals, the top-level usage) have none.
	if failureCode(errors.New("other")) != "" || failureCode(nil) != "" {
		t.Fatal("uncoded error has a code")
	}
	// A wrapped code keeps the first one.
	if failureCode(runnerFailureWrap(repositorytests.RunnerFailureRunError, runnerFailure(repositorytests.RunnerFailureRunCopy, "x"))) != repositorytests.RunnerFailureRunCopy {
		t.Fatal("inner code replaced")
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("closed") }

// The termination message file receives only the code, replacing whatever
// repository code wrote there, never the error text; an uncoded failure
// leaves it alone, and the runner never creates the file or follows a link.
func TestTerminationMessageHoldsOnlyTheCode(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "termination-log")
	if err := os.WriteFile(path, []byte("forged by the repository: a much longer message\nverdict=pass"), 0o666); err != nil {
		t.Fatal(err)
	}
	writeTerminationCode(path, runnerFailureWrap(repositorytests.RunnerFailureRunError, errors.New("secret-looking text /workspaces/x")))
	if raw, _ := os.ReadFile(path); string(raw) != repositorytests.RunnerFailureRunError {
		t.Fatalf("termination message %q", raw)
	}
	writeTerminationCode(path, errors.New("uncoded"))
	if raw, _ := os.ReadFile(path); string(raw) != repositorytests.RunnerFailureRunError {
		t.Fatalf("uncoded failure wrote %q", raw)
	}
	missing := filepath.Join(dir, "missing")
	writeTerminationCode(missing, runnerFailure(repositorytests.RunnerFailureIsolation, "x"))
	if _, err := os.Stat(missing); err == nil {
		t.Fatal("termination message file created")
	}
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("keep"), 0o666); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	writeTerminationCode(link, runnerFailure(repositorytests.RunnerFailureIsolation, "x"))
	if raw, _ := os.ReadFile(target); string(raw) != "keep" {
		t.Fatal("termination message followed a link", string(raw))
	}
}
