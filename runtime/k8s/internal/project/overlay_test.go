package project

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
)

func TestDependencyOverlayArtifactsComeFromNewReleasesOnly(t *testing.T) {
	changes := []DependencyVersionChange{
		{Path: "rest-villains/pom.xml", GroupID: "org.apache.commons", ArtifactID: "commons-text", From: "1.9", To: "1.10.0"},
		// The same release managed in another module is resolved once.
		{Path: "pom.xml", GroupID: "org.apache.commons", ArtifactID: "commons-text", Managed: true, From: "1.9", To: "1.10.0"},
		{Path: "pom.xml", GroupID: "io.quarkus.platform", ArtifactID: "quarkus-bom", Managed: true, BOM: true, From: "${quarkus.version}", To: "3.15.2"},
		// A removed version needs nothing: the managed version applies.
		{Path: "pom.xml", GroupID: "org.apache.commons", ArtifactID: "commons-lang3", From: "3.12.0", To: ""},
		// A property coordinate cannot be resolved without the POM.
		{Path: "pom.xml", GroupID: "${project.groupId}", ArtifactID: "shared", From: "1.0", To: "1.1"},
	}
	artifacts, ok := DependencyOverlayArtifacts(changes)
	if !ok {
		t.Fatal("refused")
	}
	got := OverlayArtifactsParam(artifacts)
	want := "io.quarkus.platform:quarkus-bom:3.15.2:pom\norg.apache.commons:commons-text:1.10.0:jar"
	if got != want || !ValidOverlayArtifactsParam(got) {
		t.Fatalf("%q", got)
	}
	// Nothing to resolve: no artifacts, and no parameter.
	if artifacts, ok := DependencyOverlayArtifacts(changes[3:]); !ok || len(artifacts) != 0 || OverlayArtifactsParam(artifacts) != "" {
		t.Fatal(artifacts, ok)
	}
	// A change that is not a valid recorded change refuses the whole list.
	for _, bad := range []DependencyVersionChange{
		{Path: "pom.xml", GroupID: "a", ArtifactID: "b", From: "1", To: "2-SNAPSHOT"},
		{Path: "build.gradle", GroupID: "a", ArtifactID: "b", From: "1", To: "2"},
		{Path: "pom.xml", GroupID: "a b", ArtifactID: "b", From: "1", To: "2"},
		{Path: "pom.xml", GroupID: "a", ArtifactID: "b", From: "1", To: "1"},
		{Path: "pom.xml", GroupID: "a", ArtifactID: "b", BOM: true, From: "1", To: "2"},
	} {
		if _, ok := DependencyOverlayArtifacts(append(changes[:1:1], bad)); ok {
			t.Error("accepted", bad)
		}
	}
	// Bounded like the version changes.
	many := make([]DependencyVersionChange, MaxDependencyVersionChanges+1)
	for i := range many {
		many[i] = DependencyVersionChange{Path: "pom.xml", GroupID: "g", ArtifactID: fmt.Sprintf("a%d", i), From: "1", To: "2"}
	}
	if _, ok := DependencyOverlayArtifacts(many); ok {
		t.Fatal("unbounded")
	}
	if artifacts, ok := DependencyOverlayArtifacts(many[:MaxOverlayArtifacts]); !ok || !ValidOverlayArtifactsParam(OverlayArtifactsParam(artifacts)) {
		t.Fatal("the bound itself refused")
	}
}

// The shared vectors also drive the task's own validation and the admission
// policy's expression (tools/test_tekton_ci_pipeline.py).
func TestOverlayArtifactsParamGrammarVectors(t *testing.T) {
	raw, err := os.ReadFile("testdata/overlay-artifacts.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors struct {
		Accepted []string `json:"accepted"`
		Refused  []string `json:"refused"`
	}
	if err := json.Unmarshal(raw, &vectors); err != nil || len(vectors.Accepted) == 0 || len(vectors.Refused) == 0 {
		t.Fatal(err)
	}
	for _, s := range vectors.Accepted {
		if !ValidOverlayArtifactsParam(s) {
			t.Errorf("refused %q", s)
		}
	}
	for _, s := range vectors.Refused {
		if ValidOverlayArtifactsParam(s) {
			t.Errorf("accepted %q", s)
		}
	}
	lines := make([]string, MaxOverlayArtifacts+1)
	for i := range lines {
		lines[i] = fmt.Sprintf("g:a%d:1:jar", i)
	}
	if ValidOverlayArtifactsParam(strings.Join(lines, "\n")) || !ValidOverlayArtifactsParam(strings.Join(lines[1:], "\n")) {
		t.Fatal("line bound")
	}
}
