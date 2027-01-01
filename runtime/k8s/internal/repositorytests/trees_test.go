package repositorytests

import (
	"fmt"
	"strings"
	"testing"

	delta "github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

func bundle(files map[string]string) workspacebundle.Bundle {
	b := workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: strings.Repeat("a", 40)}
	for _, path := range []string{"go.mod", "textutil/textutil.go", "textutil/textutil_test.go", "textutil/extra_test.go", "README.md"} {
		if data, ok := files[path]; ok {
			b.Files = append(b.Files, workspacebundle.File{Path: path, Mode: 0o644, Data: []byte(data)})
		}
	}
	return b
}

func TestBuildTreesSeparatesTheCandidatesTestsFromItsCode(t *testing.T) {
	base := bundle(map[string]string{"go.mod": "module x\n", "textutil/textutil.go": "old", "textutil/textutil_test.go": "old test", "README.md": "r"})
	result := bundle(map[string]string{"go.mod": "module x\n", "textutil/textutil.go": "fixed", "textutil/textutil_test.go": "new test", "textutil/extra_test.go": "added test"})
	d, err := delta.Build(base, result)
	if err != nil {
		t.Fatal(err)
	}
	trees, err := BuildTrees(base, d, testPod().Verification)
	if err != nil {
		t.Fatal(err)
	}
	contents := func(b workspacebundle.Bundle) map[string]string {
		m := map[string]string{}
		for _, f := range b.Files {
			m[f.Path] = string(f.Data)
		}
		return m
	}
	cross := contents(trees.Cross)
	if cross["textutil/textutil.go"] != "old" || cross["textutil/textutil_test.go"] != "new test" || cross["textutil/extra_test.go"] != "added test" || cross["README.md"] != "r" {
		t.Fatal("cross tree", cross)
	}
	if got := contents(trees.Candidate); got["textutil/textutil.go"] != "fixed" || got["README.md"] != "" {
		t.Fatal("candidate tree", got)
	}
	if baseTree, _ := trees.Baseline.TreeDigest(); baseTree != d.SourceTreeSHA256 {
		t.Fatal("baseline must be the base tree")
	}
	byPath := map[string]Change{}
	for _, c := range trees.Changes {
		byPath[c.Path] = c
	}
	if !byPath["README.md"].Deleted || !byPath["textutil/extra_test.go"].Added || byPath["textutil/textutil.go"].Added || len(byPath) != 4 {
		t.Fatal("changes", trees.Changes)
	}
	for run, want := range map[string]workspacebundle.Bundle{RunBaseline: trees.Baseline, RunCross: trees.Cross, RunCandidate: trees.Candidate} {
		got, ok := trees.Tree(run)
		gotTree, _ := got.TreeDigest()
		wantTree, _ := want.TreeDigest()
		if !ok || gotTree != wantTree {
			t.Fatal("tree for", run)
		}
	}
	for _, run := range []string{"candidate-1", "tests", "reference", ""} {
		if _, ok := trees.Tree(run); ok {
			t.Fatal("tree for", run)
		}
	}
}

func TestBuildTreesRefusesADeltaForAnotherBase(t *testing.T) {
	base := bundle(map[string]string{"go.mod": "module x\n", "textutil/textutil.go": "old"})
	result := bundle(map[string]string{"go.mod": "module x\n", "textutil/textutil.go": "fixed"})
	d, err := delta.Build(base, result)
	if err != nil {
		t.Fatal(err)
	}
	other := bundle(map[string]string{"go.mod": "module y\n", "textutil/textutil.go": "old"})
	if _, err := BuildTrees(other, d, testPod().Verification); err == nil {
		t.Fatal("a delta applied to another base")
	}
	v := testPod().Verification
	v.Network = "default"
	if _, err := BuildTrees(base, d, v); err == nil {
		t.Fatal("unreviewed settings accepted")
	}
}

func TestBuildTreesClassifiesDependencyVersionUpdates(t *testing.T) {
	const pom = "<project><dependencies><dependency><groupId>org.apache.commons</groupId><artifactId>commons-text</artifactId><version>%s</version></dependency></dependencies></project>\n"
	file := func(path, data string) workspacebundle.File {
		return workspacebundle.File{Path: path, Mode: 0o644, Data: []byte(data)}
	}
	v := testPod().Verification
	v.Dependencies = &project.Dependencies{CachePath: "/deps", KeyGlobs: []string{"**/pom.xml", ".mvn/**"}}
	base := workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: strings.Repeat("a", 40), Files: []workspacebundle.File{
		file(".mvn/maven.config", "-B\n"), file("a/pom.xml", fmt.Sprintf(pom, "1.9")), file("b/pom.xml", fmt.Sprintf(pom, "1.9")), file("c/pom.xml", fmt.Sprintf(pom, "1.9"))}}
	result := workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: base.SourceSHA, Files: []workspacebundle.File{
		file(".mvn/maven.config", "-B -U\n"), file("a/pom.xml", fmt.Sprintf(pom, "1.10.0")), file("b/pom.xml", fmt.Sprintf(pom, "${v}")), file("c/pom.xml", fmt.Sprintf(pom, "1.10.0")),
		file("d/pom.xml", fmt.Sprintf(pom, "1.10.0"))}}
	d, err := delta.Build(base, result)
	if err != nil {
		t.Fatal(err)
	}
	trees, err := BuildTrees(base, d, v)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]Change{}
	for _, c := range trees.Changes {
		got[c.Path] = c
	}
	for path, want := range map[string]bool{".mvn/maven.config": false, "a/pom.xml": true, "b/pom.xml": false, "c/pom.xml": true, "d/pom.xml": false} {
		if got[path].VersionOnly != want {
			t.Fatal(path, got[path])
		}
	}
	if c := got["a/pom.xml"].DependencyVersions; len(c) != 1 || c[0].From != "1.9" || c[0].To != "1.10.0" || c[0].Path != "a/pom.xml" {
		t.Fatal("changes", c)
	}
	// The cross tree keeps the base POMs: only test files are applied, and
	// a version update is not one even when testGlobs match it.
	v.TestGlobs = append(v.TestGlobs, "**/pom.xml")
	if trees, err = BuildTrees(base, d, v); err != nil {
		t.Fatal(err)
	}
	for _, f := range trees.Cross.Files {
		if (f.Path == "a/pom.xml" || f.Path == "c/pom.xml") && !strings.Contains(string(f.Data), "1.9") {
			t.Fatal("cross tree carries the candidate POM", f.Path)
		}
	}
}

// From the stored delta to the decision: a POM version update with a new
// test passes, and the same delta with any other POM change is refused.
func TestVersionUpdateDeltaDecides(t *testing.T) {
	const pom = "<project>\n  <dependencies>\n    <dependency>\n      <groupId>org.apache.commons</groupId>\n      <artifactId>commons-text</artifactId>\n      <version>%s</version>\n    </dependency>\n  </dependencies>\n</project>\n"
	file := func(path, data string) workspacebundle.File {
		return workspacebundle.File{Path: path, Mode: 0o644, Data: []byte(data)}
	}
	v := testPod().Verification
	v.Result.JUnitPath = "report.xml"
	v.Dependencies = &project.Dependencies{CachePath: "/deps", KeyGlobs: []string{"**/pom.xml"}}
	base := workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: strings.Repeat("a", 40), Files: []workspacebundle.File{
		file("m/pom.xml", fmt.Sprintf(pom, "1.9")), file("m/text.go", "package m\n")}}
	for candidatePOM, want := range map[string]string{
		fmt.Sprintf(pom, "1.10.0"):                                                      "",
		fmt.Sprintf(pom, "1.10.0") + "<!-- tail -->\n":                                  "",
		fmt.Sprintf(pom, "${commons.version}"):                                          "harness-changed",
		strings.Replace(fmt.Sprintf(pom, "1.10.0"), "commons-text", "commons-text2", 1): "harness-changed",
	} {
		result := workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: base.SourceSHA, Files: []workspacebundle.File{
			file("m/pom.xml", candidatePOM), file("m/text.go", "package m\n"), file("m/text_test.go", "package m\n")}}
		d, err := delta.Build(base, result)
		if err != nil {
			t.Fatal(err)
		}
		trees, err := BuildTrees(base, d, v)
		if err != nil {
			t.Fatal(err)
		}
		decision := Decide(v, Evidence{Baseline: baseline, Cross: cross, Candidate: runs(2, candidate), Changes: trees.Changes})
		if decision.Reason != want || decision.Passed != (want == "") {
			t.Fatal(candidatePOM, decision.Reason)
		}
		if want == "" && (len(decision.Summary.DependencyVersionChanges) != 1 || decision.Summary.DependencyVersionChanges[0].To != "1.10.0") {
			t.Fatal("summary", decision.Summary)
		}
	}
}

// A property version update (issue #1073) decides like a literal one, unless
// the property reaches another file of the candidate tree; a refused key
// file is reported as a dependency key file, not a harness glob.
func TestPropertyVersionUpdateDeltaDecides(t *testing.T) {
	const pom = "<project>\n  <properties>\n    <commons-text.version>%s</commons-text.version>\n  </properties>\n  <dependencies>\n    <dependency>\n      <groupId>org.apache.commons</groupId>\n      <artifactId>commons-text</artifactId>\n      <version>${commons-text.version}</version>\n    </dependency>\n  </dependencies>\n</project>\n"
	file := func(path, data string) workspacebundle.File {
		return workspacebundle.File{Path: path, Mode: 0o644, Data: []byte(data)}
	}
	v := testPod().Verification
	v.Result.JUnitPath = "report.xml"
	v.HarnessGlobs = []string{"pom.xml"}
	v.Dependencies = &project.Dependencies{CachePath: "/deps", KeyGlobs: []string{"**/pom.xml"}}
	inherit := "<project><dependencies><dependency><groupId>a</groupId><artifactId>b</artifactId><version>${commons-text.version}</version></dependency></dependencies></project>\n"
	for label, tc := range map[string]struct {
		path, candidatePOM string
		extra              []workspacebundle.File
		want, kind         string
	}{
		"property bump":         {"m/pom.xml", fmt.Sprintf(pom, "1.10.0"), nil, "", ""},
		"child inherits it":     {"m/pom.xml", fmt.Sprintf(pom, "1.10.0"), []workspacebundle.File{file("m/c/pom.xml", inherit)}, "harness-changed", HarnessDependencyKeyFile},
		"property to a range":   {"m/pom.xml", fmt.Sprintf(pom, "[1.10.0,)"), nil, "harness-changed", HarnessDependencyKeyFile},
		"root pom harness glob": {"pom.xml", fmt.Sprintf(pom, "1.10.0"), nil, "harness-changed", HarnessGlob},
	} {
		baseFiles := append([]workspacebundle.File{file(tc.path, fmt.Sprintf(pom, "1.9")), file("m/text.go", "package m\n")}, tc.extra...)
		base := workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: strings.Repeat("a", 40), Files: baseFiles}
		result := workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: base.SourceSHA, Files: append([]workspacebundle.File{
			file(tc.path, tc.candidatePOM), file("m/text.go", "package m\n"), file("m/text_test.go", "package m\n")}, tc.extra...)}
		d, err := delta.Build(base, result)
		if err != nil {
			t.Fatal(err)
		}
		trees, err := BuildTrees(base, d, v)
		if err != nil {
			t.Fatal(err)
		}
		decision := Decide(v, Evidence{Baseline: baseline, Cross: cross, Candidate: runs(2, candidate), Changes: trees.Changes})
		if decision.Reason != tc.want || decision.Passed != (tc.want == "") || HarnessKind(v, trees.Changes) != tc.kind {
			t.Fatal(label, decision.Reason, HarnessKind(v, trees.Changes))
		}
		if tc.want == "" {
			got := decision.Summary.DependencyVersionChanges
			if len(got) != 1 || got[0] != (project.DependencyVersionChange{Path: "m/pom.xml", GroupID: "org.apache.commons", ArtifactID: "commons-text", From: "1.9", To: "1.10.0", Property: "commons-text.version"}) {
				t.Fatal("summary", got)
			}
		}
	}
}

func TestHarnessKindCoversTooManyVersionUpdates(t *testing.T) {
	v := testPod().Verification
	v.Dependencies = &project.Dependencies{CachePath: "/deps", KeyGlobs: []string{"**/pom.xml"}}
	var changes []Change
	for i := 0; i < 2; i++ {
		path := fmt.Sprintf("m%d/pom.xml", i)
		c := Change{Path: path, VersionOnly: true}
		for j := 0; j < project.MaxDependencyVersionChanges/2+1; j++ {
			c.DependencyVersions = append(c.DependencyVersions, project.DependencyVersionChange{Path: path, GroupID: "g", ArtifactID: fmt.Sprintf("a%d", j), From: "1", To: "2"})
		}
		changes = append(changes, c)
	}
	if HarnessKind(v, changes) != HarnessDependencyKeyFile || HarnessKind(v, changes[:1]) != "" {
		t.Fatal(HarnessKind(v, changes), HarnessKind(v, changes[:1]))
	}
	decision := Decide(v, Evidence{Baseline: baseline, Cross: cross, Candidate: runs(v.Repeat, candidate), Changes: changes})
	if decision.Reason != "harness-changed" {
		t.Fatal(decision.Reason)
	}
}
