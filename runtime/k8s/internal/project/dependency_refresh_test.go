package project

import (
	"slices"
	"testing"
)

func TestDependencyKeyGlobsDefaultToMavenAndFollowTheManifest(t *testing.T) {
	if got := (Manifest{}).DependencyKeyGlobs(); !slices.Equal(got, DefaultDependencyKeyGlobs) {
		t.Fatal("a manifest without dependencies uses the Maven defaults", got)
	}
	declared := Manifest{Verification: &Verification{Dependencies: &Dependencies{CachePath: "/deps", KeyGlobs: []string{"rest-villains/pom.xml"}}}}
	got := declared.DependencyKeyGlobs()
	if !slices.Equal(got, []string{"rest-villains/pom.xml"}) {
		t.Fatal("declared keyGlobs win", got)
	}
	got[0] = "changed"
	if declared.Verification.Dependencies.KeyGlobs[0] != "rest-villains/pom.xml" {
		t.Fatal("the result aliases the manifest")
	}
	if got := (Manifest{Verification: &Verification{}}).DependencyKeyGlobs(); !slices.Equal(got, DefaultDependencyKeyGlobs) {
		t.Fatal("verification without dependencies uses the defaults", got)
	}
}

// The delivery dependency refresh is safe only for a manifest whose
// verification guards every pom.xml: one glob of harnessGlobs or
// dependencies.keyGlobs must cover a POM at the root and nested (only a **
// segment spans directories).
func TestProtectsPOMsRequiresAGlobCoveringEveryDepth(t *testing.T) {
	for _, m := range []Manifest{
		{Verification: &Verification{HarnessGlobs: []string{"**/pom.xml"}}},
		{Verification: &Verification{HarnessGlobs: []string{"pom.xml", "*/pom.xml", "**/pom.xml"}}},
		{Verification: &Verification{HarnessGlobs: []string{"**"}}},
		{Verification: &Verification{HarnessGlobs: []string{"*/**"}}},
		{Verification: &Verification{Dependencies: &Dependencies{CachePath: "/deps", KeyGlobs: []string{"**/pom.xml", ".mvn/**", "mvnw"}}}},
		{Verification: &Verification{HarnessGlobs: []string{"src/**"}, Dependencies: &Dependencies{CachePath: "/deps", KeyGlobs: []string{"**/pom.*"}}}},
	} {
		if !m.ProtectsPOMs() {
			t.Fatal("a manifest protecting its POMs is refused", m.Verification)
		}
	}
	for _, m := range []Manifest{
		{},
		{Verification: &Verification{}},
		// Fixed-depth globs leave POMs at other depths unguarded.
		{Verification: &Verification{HarnessGlobs: []string{"pom.xml"}}},
		{Verification: &Verification{HarnessGlobs: []string{"*/pom.xml"}}},
		{Verification: &Verification{HarnessGlobs: []string{"pom.xml", "*/pom.xml", "*/*/pom.xml"}}},
		{Verification: &Verification{HarnessGlobs: []string{"rest-villains/**/pom.xml"}}},
		// A first segment matching pom.xml and mod, but not every directory.
		{Verification: &Verification{HarnessGlobs: []string{"*o*/**"}}},
		{Verification: &Verification{Dependencies: &Dependencies{CachePath: "/deps", KeyGlobs: []string{"??*/**"}}}},
		{Verification: &Verification{HarnessGlobs: []string{".mvn/**", "mvnw", "mvnw.cmd"}}},
		{Verification: &Verification{Dependencies: &Dependencies{CachePath: "/deps", KeyGlobs: []string{"package-lock.json", ".npmrc"}}}},
		{Verification: &Verification{HarnessGlobs: []string{"src/**"}, Dependencies: &Dependencies{CachePath: "/deps", KeyGlobs: []string{"mvnw"}}}},
	} {
		if m.ProtectsPOMs() {
			t.Fatal("a manifest not protecting every POM is admitted", m.Verification)
		}
	}
}

func TestMatchesAnyGlobSelectsKeyFileChangesOnly(t *testing.T) {
	globs := DefaultDependencyKeyGlobs
	for _, changed := range [][]string{
		{"pom.xml"}, {"rest-villains/pom.xml"}, {"src/A.java", "rest-heroes/pom.xml"}, {".mvn/wrapper/maven-wrapper.properties"}, {"mvnw"},
	} {
		if !MatchesAnyGlob(globs, changed) {
			t.Fatal("a key-file change is not selected", changed)
		}
	}
	for _, changed := range [][]string{
		nil, {}, {"rest-villains/src/main/java/A.java"}, {"rest-villains/pom.xml.bak"}, {"docs/mvnw.md"},
		// Unclean paths never match.
		{"../pom.xml"}, {"/pom.xml"}, {"a//pom.xml"},
	} {
		if MatchesAnyGlob(globs, changed) {
			t.Fatal("a change outside the key files is selected", changed)
		}
	}
	if MatchesAnyGlob([]string{"/bad"}, []string{"bad"}) {
		t.Fatal("an invalid glob matches")
	}
}
