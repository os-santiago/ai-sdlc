package reviewflow

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/intake"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/reviewview"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/verification"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// The review gets the bound manifest's test exclusions and the changed files
// whose tests verification never ran (issue #1001), only from the manifest
// the command's policy binds.
func TestReviewTestSelectionComesFromTheBoundManifest(t *testing.T) {
	t.Cleanup(func() { project.SetInstalled(nil) })
	m := project.Manifest{Version: project.ManifestVersion, Repository: "example/service", BaseBranch: "main",
		Verification: &project.Verification{Image: "registry.example/maven@sha256:" + strings.Repeat("a", 64),
			Command:        []string{"mvn", "-f", "rest-villains/pom.xml", "test", "-Dtest=!UIResourceTests,!*IT"},
			TimeoutSeconds: 60, CPU: "1", Memory: "1Gi", EphemeralStorage: "1Gi", Network: "none", Result: project.Result{ExitCode: true},
			Repeat: 1, TestGlobs: []string{"rest-villains/src/test/**"}}}
	project.SetInstalled(&m)
	p := authority.Policy{Repository: "example/service", ProjectSHA256: m.Digest()}
	load := func() (authority.Policy, intake.Config, string, error) { return p, intake.Config{}, "", nil }
	c := verification.Command{Repository: "example/service", AuthorityRevision: p.Revision()}
	changed := []string{"rest-villains/src/main/java/Villain.java", "rest-villains/src/test/java/VillainResourceIT.java", "rest-villains/src/test/java/VillainResourceTest.java"}
	exclusions, excluded, err := testSelection(load, c, changed)
	if err != nil || !reflect.DeepEqual(exclusions, []string{"-Dtest=!UIResourceTests,!*IT"}) || !reflect.DeepEqual(excluded, []string{changed[1]}) {
		t.Fatalf("%v %q %q", err, exclusions, excluded)
	}
	m.Verification.Command = []string{"mvn", "test"}
	project.SetInstalled(&m)
	p.ProjectSHA256 = m.Digest()
	c.AuthorityRevision = p.Revision()
	if exclusions, excluded, err = testSelection(load, c, changed); err != nil || exclusions != nil || excluded != nil {
		t.Fatalf("command without exclusions: %v %q %q", err, exclusions, excluded)
	}
	c.AuthorityRevision = strings.Repeat("0", 64)
	if _, _, err = testSelection(load, c, changed); !errors.Is(err, ErrReview) {
		t.Fatal("another policy revision accepted", err)
	}
	project.SetInstalled(nil)
	c.AuthorityRevision = p.Revision()
	if _, _, err = testSelection(load, c, changed); !errors.Is(err, ErrReview) {
		t.Fatal("a cleared manifest accepted", err)
	}
}

// The excluded-files note never pushes the review body past the
// assignment's bound: a review prepared before the note still prepares.
func TestExcludedFilesNoteFitsTheBodyBound(t *testing.T) {
	excluded := []string{"src/test/java/FooIT.java"}
	if note := excludedFilesNote("body", excluded); !strings.Contains(note, `["src/test/java/FooIT.java"]`) {
		t.Fatal(note)
	}
	if excludedFilesNote("body", nil) != "" {
		t.Fatal("note without excluded files")
	}
	if note := excludedFilesNote(strings.Repeat("x", executor.MaxBodyBytes-20), excluded); note != "" {
		t.Fatal("note beyond the body bound")
	}
}

// The candidate-changes note (issue #1026) is optional context like the
// excluded-files note: it never pushes the review body past its bound.
func TestChangesNoteFitsTheBodyBound(t *testing.T) {
	file := workspacebundle.File{Path: "src/test/java/FooTest.java", Mode: 0644, Data: []byte("class FooTest {\n  @Test\n  void addsFoo() {\n  }\n}\n")}
	changes := reviewview.New(workspacebundle.Bundle{Version: workspacebundle.Version}, candidate.Delta{Changes: []candidate.Change{{Path: file.Path, After: &file}}})
	if note := changesNote("body", changes); !strings.Contains(note, `"addedTestMethods":["addsFoo"]`) {
		t.Fatal(note)
	}
	if changesNote("body", reviewview.Changes{}) != "" {
		t.Fatal("note without changes")
	}
	if note := changesNote(strings.Repeat("x", executor.MaxBodyBytes-20), changes); note != "" {
		t.Fatal("note beyond the body bound")
	}
}
