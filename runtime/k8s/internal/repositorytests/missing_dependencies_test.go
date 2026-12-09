package repositorytests

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// quarkusMissing is the live failure of issue #1082 (quarkus-super-heroes
// #35): the Quarkus bootstrap could not resolve an extension's deployment
// artifact from the offline cache.
const quarkusMissing = "[ERROR] Failed to execute goal io.quarkus.platform:quarkus-maven-plugin:3.40.1:generate-code (default) on project rest-villains: " +
	"Quarkus code generation phase has failed: Failed to collect dependencies of " +
	"io.quarkiverse.openapi.generator:quarkus-openapi-generator-server-deployment:jar:2.25.0: either its POM could not be resolved " +
	"from the available Maven repositories or the artifact does not have any dependencies while at the same time it is not a Quarkus extension"

// mavenMissing is Maven's own offline resolution failure.
const mavenMissing = "[ERROR] Failed to execute goal on project rest-villains: Could not resolve dependencies for project org.acme:rest-villains:jar:1.0: " +
	"Cannot access central in offline mode and the artifact org.acme:lib:jar:2.0 has not been downloaded from it before."

func missingDependencies(lines ...string) bool {
	f := newFailureCollector("/w", nil)
	f.locate = true
	tail := &outputTail{failure: f}
	for _, line := range lines {
		_, _ = tail.Write([]byte(line + "\n"))
	}
	tail.flush()
	return f.missingDependencies()
}

// The collector reports a missing dependency only when the output names one
// and no sign of a compiler error at all.
func TestCollectorReportsMissingDependenciesWithoutCompilerErrors(t *testing.T) {
	for name, lines := range map[string][]string{
		"quarkus bootstrap": {"[INFO] Building rest-villains", quarkusMissing, "[ERROR] -> [Help 1]"},
		"maven resolver":    {mavenMissing},
		// A whole marker line counts next to a long line without one.
		"cut line without a marker": {strings.Repeat("x", 2*maxCapturedLine), mavenMissing},
	} {
		if !missingDependencies(lines...) {
			t.Fatal(name)
		}
	}
	for name, lines := range map[string][]string{
		"no marker":           {"[ERROR] Failed to execute goal: something else", "BUILD FAILURE"},
		"with compiler error": {mavenMissing, "[ERROR] /w/src/main/java/A.java:[3,5] cannot find symbol"},
		"compiler cap":        {mavenMissing, "100 errors, only showing the first 100"},
		"unrecognized error":  {mavenMissing, "/w/src/A.java:12: error: cannot find symbol"},
		"glued error marker":  {mavenMissing, "output[ERROR] /w/A.java:[1,1] x"},
		"marker beyond a cut": {strings.Repeat("x", maxCapturedLine) + mavenMissing},
		// Issue #1092: the capture keeps the first maxCapturedLine bytes of
		// a line. A marker line cut there lost its tail, which could name
		// anything, so the evidence is incomplete, even next to a whole one.
		"cut marker line":            {mavenMissing + strings.Repeat(" x", maxCapturedLine)},
		"whole and cut marker lines": {mavenMissing, quarkusMissing + strings.Repeat(" x", maxCapturedLine)},
	} {
		if missingDependencies(lines...) {
			t.Fatal(name)
		}
	}
	// The failure summary reads the same markers.
	f := newFailureCollector("/w", nil)
	f.line(quarkusMissing, false)
	if !f.summary().MissingDependencies {
		t.Fatal("summary misses the Quarkus marker")
	}
}

// The real runner sets MissingDependencies only on a failed run it was asked
// to locate, and the line parses; a passing run never carries it.
func TestRunnerRecordsMissingDependencies(t *testing.T) {
	r, _ := runner(t, []string{"/bin/sh", "-c", `echo "` + mavenMissing + `" && exit 1`}, "target/report.xml")
	plain, err := r.Run(context.Background())
	if err != nil || plain.MissingDependencies || strings.Contains(string(plain.Encode()), "missingDependencies") {
		t.Fatalf("a run without Locate changed: %s %v", plain.Encode(), err)
	}
	r.Locate = true
	got, err := r.Run(context.Background())
	if err != nil || !got.MissingDependencies || got.CompileErrors != nil {
		t.Fatalf("located run: %s %v", got.Encode(), err)
	}
	if parsed, err := ParseRun(got.Encode()); err != nil || !parsed.MissingDependencies {
		t.Fatal("the runner's line must parse", err)
	}
	if _, err := ParseRun([]byte(`{"exitCode":0,"missingDependencies":true}`)); err == nil {
		t.Fatal("a passing run with missing dependencies parsed")
	}
	r.Verification.Command = []string{"/bin/sh", "-c", `echo "` + mavenMissing + `"; exit 0`}
	if got, err := r.Run(context.Background()); err != nil || got.MissingDependencies {
		t.Fatalf("a passing run carries missing dependencies: %+v %v", got, err)
	}
}

// unavailable is the evidence of issue #1082: the baseline passes, the
// candidate updates a dependency version and adds a test, and every
// candidate run fails before any test ran because the overlay lacks an
// artifact.
func unavailable() Evidence {
	failed := Run{ExitCode: 1, MissingDependencies: true}
	return Evidence{Baseline: baseline, Cross: cross, Candidate: runs(2, failed),
		Changes: append(append([]Change{}, changes...), bump()), Overlay: true}
}

func TestMissingDependencyStopsInsteadOfRefusing(t *testing.T) {
	v := dependencyDecision()
	d := Decide(v, unavailable())
	if d.Passed || d.Reason != CandidateDependenciesUnavailable || !InfrastructureReason(d.Reason) || d.Summary.CandidateExitCode != 1 ||
		len(d.Summary.DependencyVersionChanges) != 1 {
		t.Fatalf("missing dependency: %+v", d)
	}
	// Under the maintenance policy too (no test change).
	e := unavailable()
	e.Changes = []Change{bump()}
	if d := DecideWith(v, e, maintenance); d.Reason != CandidateDependenciesUnavailable {
		t.Fatalf("maintenance: %+v", d)
	}
	// Tests of a module that resolved and passed do not matter.
	e = unavailable()
	for i := range e.Candidate {
		e.Candidate[i].Tests = map[string]string{id("a"): Pass}
	}
	if d := Decide(v, e); d.Reason != CandidateDependenciesUnavailable {
		t.Fatalf("passing tests of another module: %+v", d)
	}
	if InfrastructureReason("candidate-failed") || InfrastructureReason("") || PassedReason(CandidateDependenciesUnavailable) {
		t.Fatal("reason classes")
	}
}

// exitAll sets every candidate repetition's exit code.
func exitAll(e Evidence, code int) Evidence {
	for i := range e.Candidate {
		e.Candidate[i].ExitCode = code
	}
	return e
}

// Each condition of the rule is required: without it the refusal stays
// "candidate-failed", repairable as before.
func TestMissingDependencyRuleRequiresEachCondition(t *testing.T) {
	v := dependencyDecision()
	for name, tc := range map[string]struct {
		v      func() Evidence
		report bool
	}{
		"baseline fails": {v: func() Evidence { e := unavailable(); e.Baseline.ExitCode = 1; return e }, report: true},
		"no version update": {v: func() Evidence {
			e := unavailable()
			e.Changes = append([]Change{}, changes...)
			return e
		}, report: true},
		"a failing test": {v: func() Evidence {
			e := unavailable()
			for i := range e.Candidate {
				e.Candidate[i].Tests = map[string]string{id("b"): Fail}
			}
			return e
		}, report: true},
		"no marker": {v: func() Evidence {
			e := unavailable()
			for i := range e.Candidate {
				e.Candidate[i].MissingDependencies = false
			}
			return e
		}, report: true},
		"one repetition without the marker": {v: func() Evidence { e := unavailable(); e.Candidate[1].MissingDependencies = false; return e }, report: true},
		"timeout": {v: func() Evidence {
			e := unavailable()
			for i := range e.Candidate {
				e.Candidate[i].ExitCode = 124
			}
			return e
		}, report: true},
		"command could not run": {v: func() Evidence {
			e := unavailable()
			for i := range e.Candidate {
				e.Candidate[i].ExitCode = 125
			}
			return e
		}, report: true},
		// Issue #1092 (decide/v8): a signal ended the run after the line,
		// so it may have failed for that reason (137: SIGKILL, for example
		// the OOM killer; 143: SIGTERM; 128 is the first signal code).
		"killed by SIGKILL": {v: func() Evidence { return exitAll(unavailable(), 137) }, report: true},
		"killed by SIGTERM": {v: func() Evidence { return exitAll(unavailable(), 143) }, report: true},
		"exit 128":          {v: func() Evidence { return exitAll(unavailable(), 128) }, report: true},
		"no report":         {v: unavailable},
	} {
		manifest := v
		if !tc.report {
			manifest.Result.JUnitPath = ""
		}
		if d := Decide(manifest, tc.v()); d.Passed || d.Reason != "candidate-failed" {
			t.Fatalf("%s: %+v", name, d)
		}
	}
	// Earlier refusals keep their order: a harness change stays one.
	e := unavailable()
	e.Changes = append(e.Changes, Change{Path: "go.mod"})
	if d := Decide(v, e); d.Reason != "harness-changed" {
		t.Fatalf("harness: %+v", d)
	}
	// Exit codes below 128 other than 124 and 125 still qualify.
	if d := Decide(v, exitAll(unavailable(), 127)); d.Reason != CandidateDependenciesUnavailable {
		t.Fatalf("exit 127: %+v", d)
	}
	// Disagreeing repetitions stay uncertain.
	e = unavailable()
	e.Candidate[1].ExitCode = 2
	if d := Decide(v, e); d.Reason != "uncertain" {
		t.Fatalf("uncertain: %+v", d)
	}
}

// The CI tool's maven tasks grep exactly MissingDependencyMarkers for their
// missingDependencies, so build_test and verification agree.
func TestCIMavenTasksGrepTheSameMissingDependencyMarkers(t *testing.T) {
	grep := regexp.MustCompile(`if grep -q -F((?: -e '[^']+')+) /tmp/maven\.log 2>/dev/null; then missing=true; fi`)
	marker := regexp.MustCompile(`-e '([^']+)'`)
	for _, task := range []string{"task-maven-build-test.yaml", "task-maven-dependencies.yaml"} {
		raw, err := os.ReadFile(filepath.Join("../../deploy/tekton-ci/ci", task))
		if err != nil {
			t.Fatal(err)
		}
		lines := grep.FindAllStringSubmatch(string(raw), -1)
		if len(lines) != 1 || strings.Count(string(raw), "missing=true") != 1 {
			t.Fatalf("%s: one missing-dependency grep expected, found %d", task, len(lines))
		}
		var got []string
		for _, m := range marker.FindAllStringSubmatch(lines[0][1], -1) {
			got = append(got, m[1])
		}
		if strings.Join(got, "\n") != strings.Join(MissingDependencyMarkers, "\n") {
			t.Fatalf("%s greps %q, verification reads %q", task, got, MissingDependencyMarkers)
		}
	}
}
