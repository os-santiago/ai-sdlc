package reviewflow

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repositorytests"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/verificationflow"
)

// A decision that counted collection failures on the base says the
// evidence is file-level (issue #1870), and one without them reads as before.
func TestReviewerSeesCollectionFailureEvidence(t *testing.T) {
	d, _ := json.Marshal(repositorytests.Decision{Passed: true, Summary: repositorytests.Summary{CrossExitCode: 2, CandidateRuns: 2, TestReport: true, FailToPass: 2,
		CollectionFailToPass: 2, CollectionErrorFiles: []string{"tests/test_autoupdate.py"}, ChangedTestFiles: []string{"tests/test_autoupdate.py"}}})
	text := verificationSummary(verificationflow.BehaviorProof{Version: verificationflow.BehaviorProofV2, Decision: d})
	if !strings.Contains(text, `2 of the failing-to-passing tests count only because their test modules ["tests/test_autoupdate.py"] could not be imported (collected) on the base code`) ||
		!strings.Contains(text, "file-level evidence") || strings.Contains(text, "compile") {
		t.Fatal(text)
	}
	plain, _ := json.Marshal(repositorytests.Decision{Passed: true, Summary: repositorytests.Summary{TestReport: true, FailToPass: 1, ChangedTestFiles: []string{}}})
	if text := verificationSummary(verificationflow.BehaviorProof{Version: verificationflow.BehaviorProofV2, Decision: plain}); strings.Contains(text, "imported") || strings.Contains(text, "file-level") {
		t.Fatal(text)
	}
}

func TestReviewerSeesTheRepositoryTestSummary(t *testing.T) {
	d, _ := json.Marshal(repositorytests.Decision{Passed: true, Summary: repositorytests.Summary{CrossExitCode: 1, CandidateRuns: 2, Weak: true, FailToPass: 1, ChangedTestFiles: []string{"textutil/textutil_test.go"}}})
	text := verificationSummary(verificationflow.BehaviorProof{Version: verificationflow.BehaviorProofV2, Decision: d})
	if !strings.Contains(text, "textutil/textutil_test.go") || !strings.Contains(text, "weak result") {
		t.Fatal(text)
	}
	if verificationSummary(verificationflow.BehaviorProof{Version: verificationflow.BehaviorProofV1}) != "" {
		t.Fatal("v1 proofs add nothing")
	}
}

// A decision that counted compile failures on the base says so (issue 972),
// and one without them reads as before.
func TestReviewerSeesCompileFailureEvidence(t *testing.T) {
	d, _ := json.Marshal(repositorytests.Decision{Passed: true, Summary: repositorytests.Summary{CrossExitCode: 1, CandidateRuns: 1, TestReport: true, FailToPass: 2,
		CompileFailToPass: 1, CompileErrorFiles: []string{"src/test/java/HeroServiceTest.java"}, ChangedTestFiles: []string{"src/test/java/HeroServiceTest.java"}}})
	text := verificationSummary(verificationflow.BehaviorProof{Version: verificationflow.BehaviorProofV2, Decision: d})
	if !strings.Contains(text, "1 of the failing-to-passing tests count only because the base code could not compile") || !strings.Contains(text, `["src/test/java/HeroServiceTest.java"]:`) {
		t.Fatal(text)
	}
	plain, _ := json.Marshal(repositorytests.Decision{Passed: true, Summary: repositorytests.Summary{TestReport: true, FailToPass: 1, ChangedTestFiles: []string{}}})
	if text := verificationSummary(verificationflow.BehaviorProof{Version: verificationflow.BehaviorProofV2, Decision: plain}); strings.Contains(text, "compile") {
		t.Fatal(text)
	}
}

// Tests the baseline noise rule did not count (decide/v10, issue #1317) are
// named for the reviewer, and a summary without them reads as before.
func TestReviewerSeesBaselineNoise(t *testing.T) {
	d, _ := json.Marshal(repositorytests.Decision{Passed: true, Summary: repositorytests.Summary{CrossExitCode: 1, CandidateRuns: 1, TestReport: true, FailToPass: 1,
		BaselineNoise: 2, CrossNoise: 1, ChangedTestFiles: []string{"rest-heroes/src/test/java/HeroPictureTests.java"}}})
	text := verificationSummary(verificationflow.BehaviorProof{Version: verificationflow.BehaviorProofV2, Decision: d})
	if !strings.Contains(text, "Not counted as failing-to-passing: 2 tests already failing in the baseline, and 1 tests failing on the base code in test files the candidate did not change.") {
		t.Fatal(text)
	}
	// Either count alone is named.
	for _, s := range []repositorytests.Summary{{BaselineNoise: 1}, {CrossNoise: 1}} {
		s.TestReport, s.FailToPass, s.ChangedTestFiles = true, 1, []string{}
		one, _ := json.Marshal(repositorytests.Decision{Passed: true, Summary: s})
		want := fmt.Sprintf("Not counted as failing-to-passing: %d tests already failing in the baseline, and %d tests failing", s.BaselineNoise, s.CrossNoise)
		if text := verificationSummary(verificationflow.BehaviorProof{Version: verificationflow.BehaviorProofV2, Decision: one}); !strings.Contains(text, want) {
			t.Fatal(text)
		}
	}
	plain, _ := json.Marshal(repositorytests.Decision{Passed: true, Summary: repositorytests.Summary{TestReport: true, FailToPass: 1, ChangedTestFiles: []string{}}})
	if text := verificationSummary(verificationflow.BehaviorProof{Version: verificationflow.BehaviorProofV2, Decision: plain}); strings.Contains(text, "Not counted") {
		t.Fatal(text)
	}
}

// A dependency version update lists every changed coordinate for the
// reviewer (issue #1036), and a summary without one reads as before.
func TestReviewerSeesDependencyVersionChanges(t *testing.T) {
	changes := []project.DependencyVersionChange{
		{Path: "rest-villains/pom.xml", GroupID: "org.apache.commons", ArtifactID: "commons-text", From: "1.9", To: "1.10.0"},
		{Path: "pom.xml", GroupID: "org.apache.commons", ArtifactID: "commons-lang3", Managed: true, From: "3.12.0", To: ""},
	}
	d, _ := json.Marshal(repositorytests.Decision{Passed: true, Summary: repositorytests.Summary{TestReport: true, FailToPass: 1, ChangedTestFiles: []string{}, DependencyVersionChanges: changes}})
	proof := verificationflow.BehaviorProof{Version: verificationflow.BehaviorProofV2, Decision: d}
	text := dependencyVersionsNote("issue", proof)
	if !strings.Contains(text, "rest-villains/pom.xml org.apache.commons:commons-text 1.9 -> 1.10.0; pom.xml org.apache.commons:commons-lang3 (dependencyManagement) 3.12.0 -> removed, managed version applies.") {
		t.Fatal(text)
	}
	if strings.Contains(verificationSummary(proof), "pom.xml") {
		t.Fatal("the dependency note is optional, never part of the summary")
	}
	// A body that fits without the note is never refused because of it.
	if note := dependencyVersionsNote(strings.Repeat("x", executor.MaxBodyBytes-len(text)+1), proof); note != "" {
		t.Fatal("note beyond the body bound")
	}
	if dependencyVersionsNote("issue", verificationflow.BehaviorProof{Version: verificationflow.BehaviorProofV1}) != "" {
		t.Fatal("v1 proofs add nothing")
	}
	bom := dependencyVersionList([]project.DependencyVersionChange{{Path: "pom.xml", GroupID: "io.quarkus.platform", ArtifactID: "quarkus-bom", Managed: true, BOM: true, From: "3.15.1", To: "3.15.2"}})
	if bom != "pom.xml io.quarkus.platform:quarkus-bom (BOM import in dependencyManagement: moves all versions it manages) 3.15.1 -> 3.15.2" {
		t.Fatal(bom)
	}
	property := dependencyVersionList([]project.DependencyVersionChange{{Path: "rest-villains/pom.xml", GroupID: "io.quarkiverse.openapi.generator", ArtifactID: "quarkus-openapi-generator-server", From: "2.24.0", To: "2.25.0", Property: "openapi-generator-server.version"}})
	if property != "rest-villains/pom.xml io.quarkiverse.openapi.generator:quarkus-openapi-generator-server via property openapi-generator-server.version 2.24.0 -> 2.25.0" {
		t.Fatal(property)
	}
	plugin := dependencyVersionList([]project.DependencyVersionChange{{Path: "pom.xml", GroupID: "io.quarkus.platform", ArtifactID: "quarkus-maven-plugin", Plugin: true, From: "3.32.1", To: "3.33.5", Property: "quarkus.version"}})
	if plugin != "pom.xml io.quarkus.platform:quarkus-maven-plugin (build plugin, moved with the platform BOM) via property quarkus.version 3.32.1 -> 3.33.5" {
		t.Fatal(plugin)
	}
	many := make([]project.DependencyVersionChange, project.MaxDependencyVersionChanges)
	for i := range many {
		many[i] = changes[0]
		many[i].Path = strings.Repeat("m", 200) + "/pom.xml"
	}
	if text := dependencyVersionList(many); len(text) > maxDependencyVersionText+512 || !strings.HasSuffix(text, " more") {
		t.Fatal("unbounded list", len(text))
	}
	plain, _ := json.Marshal(repositorytests.Decision{Passed: true, Summary: repositorytests.Summary{TestReport: true, FailToPass: 1, ChangedTestFiles: []string{}}})
	if text := dependencyVersionsNote("issue", verificationflow.BehaviorProof{Version: verificationflow.BehaviorProofV2, Decision: plain}); text != "" {
		t.Fatal(text)
	}
}

// A dependency maintenance pass tells the reviewer it passed in that mode,
// without a failing test; any other decision reads as before.
func TestReviewerIsToldOfADependencyMaintenancePass(t *testing.T) {
	d, _ := json.Marshal(repositorytests.Decision{Passed: true, Reason: repositorytests.DependencyMaintenance,
		Summary: repositorytests.Summary{TestReport: true, CandidateRuns: 2, ChangedTestFiles: []string{}, DependencyMaintenance: true}})
	text := verificationSummary(verificationflow.BehaviorProof{Version: verificationflow.BehaviorProofV2, Decision: d})
	if !strings.Contains(text, "passed in dependency maintenance mode") || !strings.Contains(text, "no test fails on the base code") {
		t.Fatal(text)
	}
	plain, _ := json.Marshal(repositorytests.Decision{Passed: true, Summary: repositorytests.Summary{TestReport: true, FailToPass: 1, ChangedTestFiles: []string{}}})
	if text := verificationSummary(verificationflow.BehaviorProof{Version: verificationflow.BehaviorProofV2, Decision: plain}); strings.Contains(text, "maintenance") {
		t.Fatal(text)
	}
}

// The dependency note flags changes that are not upgrades to a strictly
// newer release; a note of upgrades only reads as before.
func TestReviewerSeesTheDirectionOfDependencyVersionChanges(t *testing.T) {
	note := func(changes ...project.DependencyVersionChange) string {
		d, _ := json.Marshal(repositorytests.Decision{Passed: true, Summary: repositorytests.Summary{TestReport: true, FailToPass: 1, ChangedTestFiles: []string{}, DependencyVersionChanges: changes}})
		return dependencyVersionsNote("issue", verificationflow.BehaviorProof{Version: verificationflow.BehaviorProofV2, Decision: d})
	}
	up := project.DependencyVersionChange{Path: "pom.xml", GroupID: "g", ArtifactID: "up", From: "2.14.1", To: "2.17.1"}
	down := project.DependencyVersionChange{Path: "pom.xml", GroupID: "g", ArtifactID: "down", From: "2.17.1", To: "2.14.1"}
	removed := project.DependencyVersionChange{Path: "pom.xml", GroupID: "g", ArtifactID: "gone", From: "1.0", To: ""}
	if text := note(up); strings.Contains(text, "Not an upgrade") {
		t.Fatal(text)
	}
	text := note(up, down, removed)
	if !strings.Contains(text, "Not an upgrade to a strictly newer release") || !strings.Contains(text, "g:down 2.17.1 -> 2.14.1; pom.xml g:gone 1.0 -> removed") ||
		strings.Contains(text[strings.Index(text, "Not an upgrade"):], "g:up") {
		t.Fatal(text)
	}
}

// An advised dependency override (issue #1531) is named as an added BOM
// import requested by the issue, never as a downgrade or removal.
func TestReviewerSeesAnAdvisedOverride(t *testing.T) {
	added := project.DependencyVersionChange{Path: "pom.xml", GroupID: "io.opentelemetry", ArtifactID: "opentelemetry-bom", Managed: true, BOM: true, Added: true, To: "1.67.0"}
	if list := dependencyVersionList([]project.DependencyVersionChange{added}); list != "pom.xml io.opentelemetry:opentelemetry-bom (advised override: BOM import added to dependencyManagement ahead of every other BOM import, as the issue's advised override names; moves all versions it manages) added at 1.67.0" {
		t.Fatal(list)
	}
	d, _ := json.Marshal(repositorytests.Decision{Passed: true, Summary: repositorytests.Summary{TestReport: true, FailToPass: 1, ChangedTestFiles: []string{}, DependencyVersionChanges: []project.DependencyVersionChange{added}}})
	text := dependencyVersionsNote("issue", verificationflow.BehaviorProof{Version: verificationflow.BehaviorProofV2, Decision: d})
	// The fail-to-pass is not presented as proof of the resolved version: the
	// rules do not check what the test asserts, so the reviewer is asked to.
	if strings.Contains(text, "shows the resolved version moved") ||
		!strings.Contains(text, "Check that the new test asserts the resolved version of the advised package") {
		t.Fatal("override evidence overstated", text)
	}
	if !strings.Contains(text, "accepted only because the issue names exactly this advised dependency override") || strings.Contains(text, "Not an upgrade") {
		t.Fatal(text)
	}
}
