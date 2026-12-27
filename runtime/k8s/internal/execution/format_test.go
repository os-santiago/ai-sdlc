package execution

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidateformat"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/platform/metrics"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

const (
	formatSourcePath = "src/main/java/Document.java"
	formattedJava    = "class Document {\n  void run() {}\n}\n"
)

// formatManifestFixture binds a manifest with a formatter to the fixture's
// policy; the generation changes Document.java with a formatting deviation.
func formatManifestFixture(t *testing.T) func(*fixture) {
	return func(f *fixture) {
		m := project.Manifest{Version: project.ManifestVersion, Repository: f.Material.Policy.Repository, BaseBranch: "main",
			Verification: &project.Verification{Image: "registry.example/maven@sha256:" + strings.Repeat("a", 64), Command: []string{"mvn", "-o", "verify"},
				TimeoutSeconds: 300, CPU: "1", Memory: "1Gi", EphemeralStorage: "1Gi", Network: "none", Result: project.Result{ExitCode: true},
				Repeat: 1, TestGlobs: []string{"src/test/**"}, HarnessGlobs: []string{"src/pom.xml"},
				Format: &project.Format{Command: []string{"mvn", "-o", "spotless:apply"}, TimeoutSeconds: 60}},
			Publication: project.Publication{Allow: []string{"src/**"}, MaxChangedFiles: 8, MaxChangedBytes: 65536, MaxFileBytes: 32768},
			Merge:       project.Merge{RulesetID: 1, Required: []project.Check{{Context: "ci", AppID: 1}}, StrictChecks: true, ResolveThreads: true}}
		f.manifest = &m
		t.Cleanup(func() { project.SetInstalled(nil) })
		f.Material.Policy.ProjectSHA256 = m.Digest()
		f.command.AuthorityRevision = f.Material.Policy.Revision()
		f.seedReadiness(t)
		f.profileSeconds = 600
		f.sourceOverride = &workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: f.command.SourceSHA, Files: []workspacebundle.File{
			{Path: "src/pom.xml", Mode: 0644, Data: []byte("<project/>\n")},
			{Path: formatSourcePath, Mode: 0644, Data: []byte("class Document {}\n")},
			{Path: "src/main/java/Other.java", Mode: 0644, Data: []byte("class Other {}\n")},
		}}
		f.candidateChanges = map[string]string{formatSourcePath: "class Document {  void run(){} }\n"}
	}
}

// fakeFormatter answers one format run.
type fakeFormatter struct {
	result   candidateformat.Result
	err      error
	requests []formatRequest
}

func (f *fakeFormatter) format(_ context.Context, r formatRequest) (candidateformat.Result, error) {
	f.requests = append(f.requests, r)
	return f.result, f.err
}

func formattedResult(changes ...candidateformat.Change) candidateformat.Result {
	return candidateformat.Result{Version: candidateformat.ResultVersion, Idempotent: true, Removed: []string{}, Changes: changes}
}

func captureWithFormatter(t *testing.T, fake *fakeFormatter) (*lifecycleFixture, []byte, string, error, string) {
	t.Helper()
	f, l, _, raw, pod := exitedWorkerFixture(t, formatManifestFixture(t))
	candidatePrivileges(t, f.preparationFixture.fixture)
	if fake != nil {
		l.formatter = fake
	}
	end := &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), raw: raw}
	stage := "execution"
	record, err := finishGeneration(context.Background(), f.db, l, end, nil, &stage)
	return f, raw, record.Format, err, capturedState(record)
}

func storedCandidate(t *testing.T, f *lifecycleFixture) (candidate.Delta, string, string) {
	t.Helper()
	var raw []byte
	var tree, export string
	if err := f.Admin.Pool.QueryRow(`SELECT delta,candidate_tree_sha256,export_sha256 FROM execution_candidates`).Scan(&raw, &tree, &export); err != nil {
		t.Fatal(err)
	}
	d, err := candidate.Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	return d, tree, export
}

// Issue #1512: a candidate whose only deviation is formatting is captured as
// the formatted tree, so verification, review and publication all see that
// one tree; the raw export stays recorded by its digest.
func TestFormattedCandidateIsCapturedAsTheFormattedTree(t *testing.T) {
	fake := &fakeFormatter{result: formattedResult(candidateformat.Change{Path: formatSourcePath, Data: []byte(formattedJava)})}
	f, raw, format, err, state := captureWithFormatter(t, fake)
	if err != nil || len(fake.requests) != 1 {
		t.Fatal("capture", err, len(fake.requests))
	}
	exported, _ := workspacebundle.Decode(raw)
	exportedTree, _ := exported.TreeDigest()
	if fake.requests[0].TreeSHA256 != exportedTree || fake.requests[0].Manifest.Verification.Format == nil {
		t.Fatal("the formatter must run on the exported tree")
	}
	evidence, e := candidateformat.DecodeEvidence([]byte(format))
	if e != nil || evidence.Outcome != candidateformat.Applied || evidence.InputTreeSHA256 != exportedTree || evidence.Files != 1 {
		t.Fatal("evidence", format, e)
	}
	d, tree, export := storedCandidate(t, f)
	if tree != evidence.OutputTreeSHA256 || d.CandidateTreeSHA256 != tree || export != workspacebundle.Digest(raw) {
		t.Fatal("the stored delta must bind the formatted tree", tree, evidence.OutputTreeSHA256)
	}
	if len(d.Changes) != 1 || d.Changes[0].Path != formatSourcePath || string(d.Changes[0].After.Data) != formattedJava {
		t.Fatal("delta", d.Changes)
	}
	if !strings.HasSuffix(state, " format=applied formatFiles=1") {
		t.Fatal("log line", state)
	}
}

// A formatter that times out, or whose output touches a file the generation
// left alone, leaves the candidate exactly as generated, with the reason.
func TestFormatterFailureOrDisallowedChangeKeepsTheCandidate(t *testing.T) {
	for name, tc := range map[string]struct {
		fake *fakeFormatter
		want string
	}{
		// A timeout is the platform's, not the candidate's: it keeps today's
		// fail-safe path (the positive twin of the format-failed refusal).
		"timeout":        {&fakeFormatter{result: candidateformat.Result{Version: candidateformat.ResultVersion, ExitCode: 124, TimedOut: true, Removed: []string{}, Changes: []candidateformat.Change{}}}, "failed/formatter-timeout"},
		"untouched file": {&fakeFormatter{result: formattedResult(candidateformat.Change{Path: formatSourcePath, Data: []byte(formattedJava)}, candidateformat.Change{Path: "src/main/java/Other.java", Data: []byte("class Other { }\n")})}, "refused/untouched-path"},
		"harness file":   {&fakeFormatter{result: formattedResult(candidateformat.Change{Path: "src/pom.xml", Data: []byte("<project></project>\n")})}, "refused/untouched-path"},
		"pod failure":    {&fakeFormatter{err: errors.New("transport")}, "skipped/infrastructure"},
		// A formatter that did not decide (issue #1831 audits): the runner's
		// own observation (a signal, a program not found) or a shell
		// wrapper's conventions (137, 126, 127). None is a verdict on the
		// candidate, so the capture is not refused.
		"formatter killed":           {&fakeFormatter{result: candidateformat.Result{Version: candidateformat.ResultVersion, ExitCode: 125, Cause: candidateformat.CauseSignal, Removed: []string{}, Changes: []candidateformat.Change{}}}, "skipped/infrastructure"},
		"formatter not found":        {&fakeFormatter{result: candidateformat.Result{Version: candidateformat.ResultVersion, ExitCode: 127, Cause: candidateformat.CauseUnavailable, Removed: []string{}, Changes: []candidateformat.Change{}}}, "skipped/formatter-unavailable"},
		"formatter cannot execute":   {&fakeFormatter{result: candidateformat.Result{Version: candidateformat.ResultVersion, ExitCode: 126, Removed: []string{}, Changes: []candidateformat.Change{}}}, "skipped/formatter-unavailable"},
		"formatter signal via shell": {&fakeFormatter{result: candidateformat.Result{Version: candidateformat.ResultVersion, ExitCode: 137, Removed: []string{}, Changes: []candidateformat.Change{}}}, "skipped/infrastructure"},
		"no cache":                   {&fakeFormatter{err: errFormatDependencies}, "skipped/dependencies-unavailable"},
		"installation":               {nil, "skipped/installation"},
	} {
		t.Run(name, func(t *testing.T) {
			outcome, reason, _ := strings.Cut(tc.want, "/")
			before, _ := metrics.Default.Sample("ai_sdlc_candidate_format_total", outcome, reason)
			f, raw, format, err, state := captureWithFormatter(t, tc.fake)
			if err != nil {
				t.Fatal("capture", err)
			}
			exported, _ := workspacebundle.Decode(raw)
			exportedTree, _ := exported.TreeDigest()
			_, tree, _ := storedCandidate(t, f)
			if tree != exportedTree {
				t.Fatal("the candidate was rewritten")
			}
			evidence, e := candidateformat.DecodeEvidence([]byte(format))
			if e != nil || evidence.OutputTreeSHA256 != exportedTree || !strings.Contains(state, " format="+tc.want+" ") {
				t.Fatal("evidence", format, state, e)
			}
			// The outcome is counted, so an operator sees a formatter
			// that cannot run across captures (issue #1831).
			if after, _ := metrics.Default.Sample("ai_sdlc_candidate_format_total", outcome, reason); after != before+1 {
				t.Fatal("format outcome not counted", before, after)
			}
		})
	}
}

// Issue #1831: a formatter that exits nonzero refused the candidate's tree
// (ruff format refuses an unparseable file with exit 2). The candidate is not
// handed to verification unformatted and unnoticed: the capture is refused
// as format-failed, no candidate row is written and the request stops with
// that reason.
func TestFormatterExitRefusesTheCapture(t *testing.T) {
	// 125 and 200 exited by the formatter itself are verdicts too.
	for _, code := range []int{1, 2, 123, 124, 125, 200} {
		fake := &fakeFormatter{result: candidateformat.Result{Version: candidateformat.ResultVersion, ExitCode: code, Removed: []string{}, Changes: []candidateformat.Change{}}}
		f, _, _, err, _ := captureWithFormatter(t, fake)
		if DiagnosticStage(err) != "capture-format-failed" || len(fake.requests) != 1 {
			t.Fatal(code, err, DiagnosticStage(err))
		}
		var candidates int
		var reason string
		if e := f.Admin.Pool.QueryRow(`SELECT (SELECT count(*) FROM execution_candidates), (SELECT stop_reason FROM execution_requests)`).Scan(&candidates, &reason); e != nil || candidates != 0 || reason != "capture-format-failed" {
			t.Fatal(code, candidates, reason, e)
		}
	}
}

// Manifests without a formatter run and record exactly as before.
func TestNoFormatSectionRecordsNothing(t *testing.T) {
	f, l, _, raw, pod := exitedWorkerFixture(t)
	candidatePrivileges(t, f.preparationFixture.fixture)
	fake := &fakeFormatter{}
	l.formatter = fake
	end := &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), raw: raw}
	stage := "execution"
	record, err := finishGeneration(context.Background(), f.db, l, end, nil, &stage)
	if err != nil || record.Format != "" || len(fake.requests) != 0 || capturedState(record) != "candidate-captured" {
		t.Fatal("format ran without a section", err, record.Format)
	}
}

// The format run starts only with both formatter timeouts and the pod's
// start left before capture's own bound.
func TestFormatIsSkippedWithoutClaimTime(t *testing.T) {
	_, l, _, raw, _ := exitedWorkerFixture(t, formatManifestFixture(t))
	fake := &fakeFormatter{result: formattedResult()}
	l.formatter = fake
	attempt := l.formatCandidate(context.Background(), raw, time.Now().Add(time.Minute))
	if attempt == nil || attempt.skip != candidateformat.SkipTime || len(fake.requests) != 0 {
		t.Fatal("format ran without time", attempt)
	}
	if l.formatCandidate(context.Background(), l.prepared.Source(), time.Now().Add(time.Hour)) != nil {
		t.Fatal("an unchanged export was formatted")
	}
	reserve := time.Now().Add(time.Hour)
	if attempt := l.formatCandidate(context.Background(), raw, reserve); attempt == nil || attempt.skip != "" || len(fake.requests) != 1 ||
		!fake.requests[0].Deadline.Equal(reserve.Add(-formatCleanupBound)) {
		t.Fatal("the run must end formatCleanupBound before reserve", attempt, fake.requests)
	}
	if FormatID("a", strings.Repeat("b", 64)) == FormatID("a", strings.Repeat("c", 64)) || !strings.HasPrefix(FormatID("a", "b"), "format-") {
		t.Fatal("format id")
	}
}

// A skip is recorded as such even when capture changed the tree (an
// external review repair drops its declaration before capture).
func TestFormatSkipIsDecidedBeforeTheTreeCheck(t *testing.T) {
	tree := workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: strings.Repeat("a", 40), Files: []workspacebundle.File{{Path: "a.txt", Mode: 0644, Data: []byte("a\n")}}}
	a := &formatAttempt{tree: strings.Repeat("b", 64), skip: candidateformat.SkipExternalReview}
	if _, e := a.apply(project.Manifest{}, tree, tree); e.Reason != candidateformat.SkipExternalReview {
		t.Fatal("skip reason", e)
	}
	a.skip = ""
	if _, e := a.apply(project.Manifest{}, tree, tree); e.Reason != candidateformat.SkipCandidateInvalid {
		t.Fatal("another tree must not be formatted", e)
	}
}

// A failed deletion is kept and retried after a later run's own, bounded.
func TestFailedFormatCleanupIsKeptForRetry(t *testing.T) {
	var s leftoverSet
	for i := 0; i < maxFormatLeftovers+3; i++ {
		// A nil plan fails every deletion.
		s.clean(context.Background(), formatLeftover{podUID: "p", configUID: "c"})
	}
	if len(s.pending) != maxFormatLeftovers {
		t.Fatal("leftovers", len(s.pending))
	}
	s = leftoverSet{}
	s.clean(context.Background(), formatLeftover{})
	if len(s.pending) != 0 {
		t.Fatal("nothing acknowledged must be kept", s.pending)
	}
}
