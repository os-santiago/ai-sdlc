package tektontasks

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"
)

// MaxJournaledRuns is how many runs the tool journal keeps for one model
// allocation (store.MaxToolCalls). A base-dependency check is a run of its
// own, so it is started only while the generation's whole call budget still
// fits the journal after it (ToolBudget.reserveExtraRun).
const MaxJournaledRuns = 8

// BaseDependencyMinSeconds is the least time a base-dependency check must
// have left in its call's window to start: an offline compile of one module
// (checkout, apply, Maven) takes about a minute before any test runs.
const BaseDependencyMinSeconds = 60

// baseDependencyMinimum is BaseDependencyMinSeconds, and baseDependencyMargin
// is kept from the call's window after a base-dependency check, for the
// cancellation of an unfinished run, its journal entry and the answer
// (variables for tests). Those cleanups have their own bound (cleanupTimeout)
// but normally take well under a second; the margin, on top of the
// dispatch's own (execution toolAnswerMargin), keeps the call's answer in
// its window unless the API or the journal is degraded, as for the call's
// own run.
var (
	baseDependencyMinimum = BaseDependencyMinSeconds * time.Second
	baseDependencyMargin  = 15 * time.Second
)

// Reasons a base-dependency check did not produce a result.
const (
	BaseDependencySkippedTime    = "no-time-left"
	BaseDependencySkippedJournal = "journal-full"
	BaseDependencyUnfinished     = "unfinished"
	BaseDependencyFailed         = "run-failed"
)

// BaseDependencyCheck is the second run of a maven-build-test call whose
// candidate changes pom.xml files and whose own run stopped at dependency
// resolution (MavenSummary.MissingDependencies) without any compiler error,
// so it gave no compile signal: the tool's offline cache is
// filled from the base revision, so a release the candidate moves to is
// usually not in it, and the run could not compile anything. The check runs
// the same module with the candidate minus its pom.xml sections, against the
// base revision's dependency versions, so the generator still learns about
// compiler errors and failing tests in its other changes (issue #1084).
// Either PipelineRun, Tree, Passed and Summary are set, or Skipped names why
// no result exists.
type BaseDependencyCheck struct {
	PipelineRun string          `json:"pipelineRun,omitempty"`
	Tree        string          `json:"tree,omitempty"`
	Passed      bool            `json:"passed"`
	Summary     json.RawMessage `json:"summary,omitempty"`
	Skipped     string          `json:"skipped,omitempty"`
}

// BaseDependencyNote is the fixed, trusted text that precedes a result with
// a base-dependency check.
const BaseDependencyNote = "The candidate's run stopped at dependency resolution (missingDependencies): the CI tool's offline cache " +
	"holds the base revision's dependencies, not the new releases your pom.xml changes name, so it compiled nothing. " +
	"The controller therefore ran the same module once more with all your changes except the pom.xml files, against the base " +
	"revision's dependency versions (baseDependencies below; skipped names why it has no result). Its compiler errors and failing " +
	"tests are in your other changes, unless they come from an API or a behaviour only the new releases provide: do not undo your " +
	"pom.xml changes to fix those. Fix the rest and check again; verification resolves the new releases and decides."

// WithoutPOMChanges returns diff without its build POM sections, and whether
// it had at least one such section and keeps at least one other. Sections
// start at "diff --git " lines (the tools server's git diff and the
// controller's rebased patch both write one per path, and a hunk line never
// starts with it); a section is a build POM's when its header names a path
// whose last element is pom.xml, quoted or not, outside every src directory:
// a pom.xml inside a src tree is a fixture Maven never resolves
// (src/test/resources/pom.xml), so its section stays (#1086). A diff without
// section headers is returned unchanged with false.
func WithoutPOMChanges(diff string) (string, bool) {
	var kept strings.Builder
	removed, others := false, false
	pom := false
	for _, line := range strings.SplitAfter(diff, "\n") {
		if strings.HasPrefix(line, "diff --git ") {
			header := strings.TrimRight(line, "\n")
			pom = (strings.HasSuffix(header, "/pom.xml") || strings.HasSuffix(header, `/pom.xml"`)) &&
				!strings.Contains(header, "/src/")
			if pom {
				removed = true
			} else {
				others = true
			}
		}
		if !pom {
			kept.WriteString(line)
		}
	}
	if !removed || !others {
		return diff, false
	}
	return kept.String(), true
}

// baseDependencyDigest is the journal digest of a call's base-dependency
// check: derived from the call's own digest, so the two entries differ.
func baseDependencyDigest(callDigest string) string {
	sum := sha256.Sum256([]byte("ai-sdlc.tool-base-dependencies/v1\n" + callDigest))
	return hex.EncodeToString(sum[:])
}

// baseDependencyCheck runs a call's base-dependency check (BaseDependencyCheck)
// within the call's own deadline (ctx) and budget reservation, and returns
// nil when none applies: the candidate changes no pom.xml file, or nothing
// else. Nothing it does fails the call: a check that cannot run or finish
// reports why in Skipped.
func baseDependencyCheck(ctx context.Context, cluster Cluster, journal ToolJournal, budget *ToolBudget, request Request,
	callDigest, revision, runtimeClass string, poll time.Duration) *BaseDependencyCheck {
	stripped, ok := WithoutPOMChanges(string(request.Candidate))
	if !ok {
		return nil
	}
	base := request
	base.Candidate = []byte(stripped)
	base.CandidateConfigMap = NewCandidateName(base.Candidate)
	if base.Validate() != nil {
		return nil
	}
	deadline, bounded := ctx.Deadline()
	if bounded && time.Until(deadline)-baseDependencyMargin < baseDependencyMinimum {
		return &BaseDependencyCheck{Skipped: BaseDependencySkippedTime}
	}
	if !budget.reserveExtraRun() {
		return &BaseDependencyCheck{Skipped: BaseDependencySkippedJournal}
	}
	runCtx, cancel := ctx, context.CancelFunc(func() {})
	if bounded {
		runCtx, cancel = context.WithDeadline(ctx, deadline.Add(-baseDependencyMargin))
	}
	defer cancel()
	run, err := journaledRun(runCtx, cluster, journal, base, baseDependencyDigest(callDigest), revision, runtimeClass, poll, false)
	if err != nil {
		if runCtx.Err() != nil {
			return &BaseDependencyCheck{Skipped: BaseDependencyUnfinished}
		}
		return &BaseDependencyCheck{Skipped: BaseDependencyFailed}
	}
	return &BaseDependencyCheck{PipelineRun: run.outcome.Name, Tree: run.outcome.Tree, Passed: run.passed, Summary: json.RawMessage(run.outcome.Summary)}
}

// changesBuildPOM reports whether diff has a build POM section, by the rule
// of WithoutPOMChanges (a pom.xml outside every src directory).
func changesBuildPOM(diff string) bool {
	for _, line := range strings.Split(diff, "\n") {
		if strings.HasPrefix(line, "diff --git ") &&
			(strings.HasSuffix(line, "/pom.xml") || strings.HasSuffix(line, `/pom.xml"`)) && !strings.Contains(line, "/src/") {
			return true
		}
	}
	return false
}
