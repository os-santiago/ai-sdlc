package repositorytests

import (
	"os"
	"strings"
	"testing"

	delta "github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// The advised dependency override (issue #1531) from the stored delta to the
// decision, on the real fork pom.

const (
	overrideEntry  = "<dependency>\n                <groupId>io.opentelemetry</groupId>\n                <artifactId>opentelemetry-bom</artifactId>\n                <version>1.67.0</version>\n                <type>pom</type>\n                <scope>import</scope>\n            </dependency>\n            "
	platformImport = "<dependency>\n                <groupId>io.quarkus.platform</groupId>"
	overrideLine   = "<!-- ai-sdlc-advised-override: pom.xml io.opentelemetry:opentelemetry-bom:1.67.0 -->"
	overrideTest   = "src/test/java/VulnerabilityRegressionTest.java"
)

func overrideFiles(t *testing.T, candidatePOM func(string) string, test bool) (workspacebundle.Bundle, delta.Delta) {
	t.Helper()
	raw, err := os.ReadFile("../project/testdata/otel-example-quarkus-pom.xml")
	if err != nil {
		t.Fatal(err)
	}
	file := func(path, data string) workspacebundle.File {
		return workspacebundle.File{Path: path, Mode: 0o644, Data: []byte(data)}
	}
	base := workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: strings.Repeat("a", 40), Files: []workspacebundle.File{
		file("pom.xml", string(raw)), file("src/main/java/App.java", "class App {}\n")}}
	files := []workspacebundle.File{file("pom.xml", candidatePOM(string(raw))), file("src/main/java/App.java", "class App {}\n")}
	if test {
		files = append(files, file(overrideTest, "class VulnerabilityRegressionTest {}\n"))
	}
	result := workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: base.SourceSHA, Files: files}
	d, err := delta.Build(base, result)
	if err != nil {
		t.Fatal(err)
	}
	return base, d
}

func overrideVerification() project.Verification {
	v := testPod().Verification
	v.TestGlobs = []string{"src/test/**"}
	v.Result.JUnitPath = "report.xml"
	v.Dependencies = &project.Dependencies{CachePath: "/deps", KeyGlobs: []string{"**/pom.xml", ".mvn/**"}}
	return v
}

func addOverride(pom string) string {
	return strings.Replace(pom, platformImport, overrideEntry+platformImport, 1)
}

func parsedOverride(t *testing.T, body string) *project.AdvisedOverride {
	t.Helper()
	o, ok := project.ParseAdvisedOverride(body)
	if !ok {
		return nil
	}
	return &o
}

func TestAdvisedOverrideDeltaDecides(t *testing.T) {
	v := overrideVerification()
	issue := "Import the family BOM.\n\n" + overrideLine + "\n"
	base, d := overrideFiles(t, addOverride, true)
	trees, err := BuildTreesWith(base, d, v, parsedOverride(t, issue))
	if err != nil {
		t.Fatal(err)
	}
	decision := Decide(v, Evidence{Baseline: baseline, Cross: cross, Candidate: runs(2, candidate), Changes: trees.Changes, Overlay: true})
	want := project.DependencyVersionChange{Path: "pom.xml", GroupID: "io.opentelemetry", ArtifactID: "opentelemetry-bom", Managed: true, BOM: true, Added: true, To: "1.67.0"}
	if !decision.Passed || decision.Reason != "" || len(decision.Summary.DependencyVersionChanges) != 1 || decision.Summary.DependencyVersionChanges[0] != want {
		t.Fatal(decision)
	}
	// The cross tree keeps the base POM, so the regression test runs
	// against the platform's version there.
	for _, f := range trees.Cross.Files {
		if f.Path == "pom.xml" && strings.Contains(string(f.Data), "opentelemetry-bom") {
			t.Fatal("cross tree carries the override")
		}
	}

	// The same delta without the marker, or with another issue body, is a
	// harness change, exactly as on main.
	for label, body := range map[string]string{
		"no marker":     "Import the family BOM.\n",
		"two markers":   overrideLine + "\n" + overrideLine + "\n",
		"other version": strings.Replace(overrideLine, "1.67.0", "1.68.0", 1),
		"other module":  strings.Replace(overrideLine, " pom.xml", " a/pom.xml", 1),
	} {
		trees, err := BuildTreesWith(base, d, v, parsedOverride(t, body))
		if err != nil {
			t.Fatal(err)
		}
		e := Evidence{Baseline: baseline, Cross: cross, Candidate: runs(2, candidate), Changes: trees.Changes, Overlay: true}
		if got := Decide(v, e); got.Passed || got.Reason != "harness-changed" || HarnessKind(v, trees.Changes) != HarnessDependencyKeyFile {
			t.Fatal(label, got.Reason)
		}
	}

	// harnessGlobs naming the pom keep it harness whatever the marker.
	h := v
	h.HarnessGlobs = []string{"pom.xml"}
	trees, err = BuildTreesWith(base, d, h, parsedOverride(t, issue))
	if err != nil {
		t.Fatal(err)
	}
	if got := Decide(h, Evidence{Baseline: baseline, Cross: cross, Candidate: runs(2, candidate), Changes: trees.Changes}); got.Reason != "harness-changed" {
		t.Fatal("harness glob", got.Reason)
	}

	// Anything besides the override in the pom is a harness change.
	_, extra := overrideFiles(t, func(pom string) string {
		return strings.Replace(addOverride(pom), "<version>3.27.7</version>", "<version>3.27.8</version>", 1)
	}, true)
	trees, err = BuildTreesWith(base, extra, v, parsedOverride(t, issue))
	if err != nil {
		t.Fatal(err)
	}
	if got := Decide(v, Evidence{Baseline: baseline, Cross: cross, Candidate: runs(2, candidate), Changes: trees.Changes}); got.Reason != "harness-changed" {
		t.Fatal("extra change", got.Reason)
	}
}

// Dependency maintenance never accepts an override: without a test that
// fails on the base code, nothing shows the resolved version moved.
func TestAdvisedOverrideNeverPassesInMaintenanceMode(t *testing.T) {
	v := overrideVerification()
	base, d := overrideFiles(t, addOverride, false)
	trees, err := BuildTreesWith(base, d, v, parsedOverride(t, overrideLine))
	if err != nil {
		t.Fatal(err)
	}
	same := Run{ExitCode: 0, Tests: map[string]string{id("a"): Pass, id("b"): Pass}}
	got := DecideWith(v, Evidence{Baseline: same, Cross: same, Candidate: runs(2, same), Changes: trees.Changes, Overlay: true}, maintenance)
	if got.Passed || got.Reason != "no-test-change" || got.Summary.DependencyMaintenance {
		t.Fatal(got)
	}
	if Upgrade(trees.Changes[0].DependencyVersions[0]) {
		t.Fatal("an added import counted as an upgrade")
	}
}

// Without an override, BuildTreesWith is BuildTrees: the same changes for
// every delta of the version update tests.
func TestBuildTreesWithoutOverrideIsUnchanged(t *testing.T) {
	v := overrideVerification()
	for _, mutate := range []func(string) string{
		addOverride,
		func(p string) string {
			return strings.Replace(p, "<quarkus.version>3.32.1<", "<quarkus.version>3.33.5<", 1)
		},
		func(p string) string {
			return strings.Replace(p, "<version>3.27.7</version>", "<version>3.27.8</version>", 1)
		},
		func(p string) string { return p + "<!-- tail -->\n" },
	} {
		base, d := overrideFiles(t, mutate, true)
		a, errA := BuildTrees(base, d, v)
		b, errB := BuildTreesWith(base, d, v, nil)
		if errA != nil || errB != nil || len(a.Changes) != len(b.Changes) {
			t.Fatal(errA, errB)
		}
		// With a marker, what the version update grammar decides is
		// decided the same: the override is read only for a pom.xml
		// change that grammar refuses.
		if strings.Contains(mutate(platformImport), "opentelemetry-bom") {
			continue
		}
		withMarker, err := BuildTreesWith(base, d, v, parsedOverride(t, overrideLine))
		if err != nil || len(withMarker.Changes) != len(a.Changes) {
			t.Fatal(err)
		}
		for i := range a.Changes {
			if a.Changes[i].VersionOnly != withMarker.Changes[i].VersionOnly || len(a.Changes[i].DependencyVersions) != len(withMarker.Changes[i].DependencyVersions) {
				t.Fatal("marker changed a decision", a.Changes[i], withMarker.Changes[i])
			}
		}
		for i := range a.Changes {
			x, y := a.Changes[i], b.Changes[i]
			if x.Path != y.Path || x.VersionOnly != y.VersionOnly || len(x.DependencyVersions) != len(y.DependencyVersions) {
				t.Fatal(x, y)
			}
			for j := range x.DependencyVersions {
				if x.DependencyVersions[j] != y.DependencyVersions[j] {
					t.Fatal(x.DependencyVersions[j], y.DependencyVersions[j])
				}
			}
		}
	}
}

// Accepting an advised override widens what a candidate may change, so the
// rules version moved (decide/v13, and decide/v14 since issue #1870): commands signed under decide/v12 no
// longer verify, and no candidate passes under rules it was not signed for.
func TestAdvisedOverrideChangesTheRulesVersion(t *testing.T) {
	if RulesVersion != "decide/v14" {
		t.Fatal("rules version", RulesVersion)
	}
}
