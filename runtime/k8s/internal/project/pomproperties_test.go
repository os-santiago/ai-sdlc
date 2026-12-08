package project

import (
	"strings"
	"testing"
)

// propertyPOM mirrors the live case (issue #1073): a module POM whose
// dependency reads its version from a property.
const propertyPOM = `<?xml version="1.0" encoding="UTF-8"?>
<project xmlns="http://maven.apache.org/POM/4.0.0">
  <modelVersion>4.0.0</modelVersion>
  <artifactId>rest-villains</artifactId>
  <properties>
    <openapi-generator-server.version>2.24.0</openapi-generator-server.version>
    <surefire-plugin.version>3.2.5</surefire-plugin.version>
    <maven.compiler.release>21</maven.compiler.release>
  </properties>
  <dependencyManagement>
    <dependencies>
      <dependency>
        <groupId>io.quarkiverse.openapi.generator</groupId>
        <artifactId>quarkus-openapi-generator-server</artifactId>
        <version>${openapi-generator-server.version}</version>
      </dependency>
    </dependencies>
  </dependencyManagement>
  <dependencies>
    <dependency>
      <groupId>io.quarkiverse.openapi.generator</groupId>
      <artifactId>quarkus-openapi-generator-server</artifactId>
      <version>${openapi-generator-server.version}</version>
    </dependency>
    <dependency>
      <groupId>org.apache.commons</groupId>
      <artifactId>commons-text</artifactId>
      <version>1.9</version>
    </dependency>
  </dependencies>
  <build>
    <plugins>
      <plugin>
        <artifactId>maven-surefire-plugin</artifactId>
        <version>${surefire-plugin.version}</version>
      </plugin>
    </plugins>
  </build>
</project>
`

const (
	serverProperty = "<openapi-generator-server.version>2.24.0</openapi-generator-server.version>"
	serverBumped   = "<openapi-generator-server.version>2.25.0</openapi-generator-server.version>"
)

func propertyChanges(t *testing.T, candidate string) ([]DependencyVersionChange, bool) {
	t.Helper()
	return DependencyVersionChanges("rest-villains/pom.xml", []byte(propertyPOM), []byte(candidate))
}

func TestPropertyVersionUpdatesAreAccepted(t *testing.T) {
	server := func(managed bool) DependencyVersionChange {
		return DependencyVersionChange{Path: "rest-villains/pom.xml", GroupID: "io.quarkiverse.openapi.generator", ArtifactID: "quarkus-openapi-generator-server",
			Managed: managed, From: "2.24.0", To: "2.25.0", Property: "openapi-generator-server.version"}
	}
	for name, tc := range map[string]struct {
		candidate string
		want      []DependencyVersionChange
	}{
		"property bump": {replaceOnce(t, propertyPOM, serverProperty, serverBumped), []DependencyVersionChange{server(false), server(true)}},
		"property bump and a literal bump": {
			replaceOnce(t, replaceOnce(t, propertyPOM, serverProperty, serverBumped), "<version>1.9</version>", "<version>1.10.0</version>"),
			[]DependencyVersionChange{
				{Path: "rest-villains/pom.xml", GroupID: "io.quarkiverse.openapi.generator", ArtifactID: "quarkus-openapi-generator-server", From: "2.24.0", To: "2.25.0", Property: "openapi-generator-server.version"},
				{Path: "rest-villains/pom.xml", GroupID: "org.apache.commons", ArtifactID: "commons-text", From: "1.9", To: "1.10.0"},
				server(true),
			},
		},
		"padded value": {replaceOnce(t, propertyPOM, serverProperty, "<openapi-generator-server.version>\n      2.25.0\n    </openapi-generator-server.version>"), []DependencyVersionChange{server(false), server(true)}},
	} {
		got, ok := propertyChanges(t, tc.candidate)
		if !ok || len(got) != len(tc.want) {
			t.Fatalf("%s: got %v %v", name, got, ok)
		}
		for i := range got {
			if got[i] != tc.want[i] || !ValidDependencyVersionChange(got[i]) {
				t.Fatalf("%s: change %d is %+v, want %+v", name, i, got[i], tc.want[i])
			}
		}
	}
}

func TestOtherPropertyChangesAreNotVersionUpdates(t *testing.T) {
	bumped := replaceOnce(t, propertyPOM, serverProperty, serverBumped)
	for name, candidate := range map[string]string{
		"plugin property":         replaceOnce(t, propertyPOM, "<surefire-plugin.version>3.2.5</surefire-plugin.version>", "<surefire-plugin.version>3.5.0</surefire-plugin.version>"),
		"reserved prefix":         replaceOnce(t, propertyPOM, "<maven.compiler.release>21</maven.compiler.release>", "<maven.compiler.release>17</maven.compiler.release>"),
		"snapshot value":          replaceOnce(t, propertyPOM, serverProperty, "<openapi-generator-server.version>2.25.0-SNAPSHOT</openapi-generator-server.version>"),
		"range value":             replaceOnce(t, propertyPOM, serverProperty, "<openapi-generator-server.version>[2.25.0,)</openapi-generator-server.version>"),
		"property value":          replaceOnce(t, propertyPOM, serverProperty, "<openapi-generator-server.version>${other}</openapi-generator-server.version>"),
		"empty value":             replaceOnce(t, propertyPOM, serverProperty, "<openapi-generator-server.version></openapi-generator-server.version>"),
		"value with attribute":    replaceOnce(t, propertyPOM, serverProperty, `<openapi-generator-server.version a="b">2.25.0</openapi-generator-server.version>`),
		"value split by comment":  replaceOnce(t, propertyPOM, serverProperty, "<openapi-generator-server.version>2.2<!-- x -->5.0</openapi-generator-server.version>"),
		"renamed property":        replaceOnce(t, propertyPOM, serverProperty, "<openapi-generator.version>2.25.0</openapi-generator.version>"),
		"added property":          replaceOnce(t, propertyPOM, serverProperty, serverProperty+"<x.version>1.0</x.version>"),
		"removed property":        replaceOnce(t, propertyPOM, "<surefire-plugin.version>3.2.5</surefire-plugin.version>", ""),
		"prefixed property":       replaceOnce(t, propertyPOM, serverProperty, `<p:openapi-generator-server.version xmlns:p="x">2.25.0</p:openapi-generator-server.version>`),
		"properties attribute":    replaceOnce(t, bumped, "<properties>", `<properties a="b">`),
		"also read by a plugin":   replaceOnce(t, bumped, "<version>${surefire-plugin.version}</version>", "<version>${openapi-generator-server.version}</version>"),
		"also read by a property": replaceOnce(t, bumped, "<maven.compiler.release>21</maven.compiler.release>", "<maven.compiler.release>21</maven.compiler.release><x>${openapi-generator-server.version}</x>"),
		"read inside a version":   replaceOnce(t, bumped, "<version>${openapi-generator-server.version}</version>", "<version>${openapi-generator-server.version}-jre</version>"),
		"read in an attribute":    replaceOnce(t, bumped, "<modelVersion>", `<modelVersion a="${openapi-generator-server.version}">`),
		"read by an artifactId":   replaceOnce(t, bumped, "<artifactId>commons-text</artifactId>", "<artifactId>commons-text${openapi-generator-server.version}</artifactId>"),
		"redefined in a profile":  replaceOnce(t, bumped, "<build>", "<profiles><profile><properties>"+serverProperty+"</properties></profile></profiles><build>"),
		"defined twice":           replaceOnce(t, bumped, "</properties>", "</properties><properties>"+serverBumped+"</properties>"),
		"read by no dependency": strings.ReplaceAll(replaceOnce(t, propertyPOM, serverProperty, serverBumped),
			"<version>${openapi-generator-server.version}</version>", "<version>2.24.0</version>"),
		"read through project.properties": replaceOnce(t, bumped, "<version>${surefire-plugin.version}</version>", "<version>${project.properties(openapi-generator-server.version)}</version>"),
		"read through a char reference":   replaceOnce(t, bumped, "<version>${surefire-plugin.version}</version>", "<version>${openapi-generator-server&#46;version}</version>"),
		"mentioned in a plugin setting":   replaceOnce(t, bumped, "<artifactId>maven-surefire-plugin</artifactId>", "<artifactId>maven-surefire-plugin</artifactId><configuration><argLine>-Dv=openapi-generator-server.version</argLine></configuration>"),
		"dependency changed too":          replaceOnce(t, bumped, "<artifactId>quarkus-openapi-generator-server</artifactId>\n      <version>", "<artifactId>quarkus-openapi-generator-server</artifactId>\n      <scope>test</scope>\n      <version>"),
	} {
		if got, ok := propertyChanges(t, candidate); ok {
			t.Fatalf("%s: accepted as a version update: %v", name, got)
		}
	}
}

func TestVersionProperty(t *testing.T) {
	for name, want := range map[string]bool{
		"openapi-generator-server.version": true, "quarkus.platform.version": true, "commons_text_version": true, "commonsTextVersion": true,
		"commons_text": false, "surefire.rerunFailingTestsCount": false, "surefire.version": false, "jacoco.version": false, "skipTests": false, "versions": false,
		"project.version": false, "maven.compiler.release": false, "env.HOME": false, "settings.localRepository": false,
		"basedir": false, "version": false, "": false, ".x": false, "a b": false, "a${b}": false,
	} {
		if versionProperty(name) != want {
			t.Error(name)
		}
	}
	if ValidDependencyVersionChange(DependencyVersionChange{Path: "pom.xml", GroupID: "g", ArtifactID: "a", From: "1", To: "", Property: "x.version"}) {
		t.Fatal("a property change always has a new value")
	}
	if ValidDependencyVersionChange(DependencyVersionChange{Path: "pom.xml", GroupID: "g", ArtifactID: "a", From: "1", To: "2", Property: "maven.x"}) {
		t.Fatal("reserved property accepted")
	}
}

func TestPropertyReferencesIsolated(t *testing.T) {
	changes, ok := propertyChanges(t, replaceOnce(t, propertyPOM, serverProperty, serverBumped))
	if !ok {
		t.Fatal("not a version update")
	}
	own := DependencyFile{Path: "rest-villains/pom.xml", Data: []byte(propertyPOM)}
	sibling := DependencyFile{Path: "rest-heroes/pom.xml", Data: []byte(propertyPOM)}
	for name, tc := range map[string]struct {
		files []DependencyFile
		want  bool
	}{
		"only the pom itself":             {[]DependencyFile{own, {Path: "rest-villains/src/main/java/A.java", Data: []byte("class A {}")}}, true},
		"sibling defines its own value":   {[]DependencyFile{own, sibling}, true},
		"child inherits the property":     {[]DependencyFile{own, {Path: "rest-villains/child/pom.xml", Data: []byte(strings.Replace(propertyPOM, serverProperty, "", 1))}}, false},
		"filtered resource":               {[]DependencyFile{own, {Path: "rest-villains/src/main/resources/version.txt", Data: []byte("v=${openapi-generator-server.version}\n")}}, false},
		"at-delimited resource":           {[]DependencyFile{own, {Path: "rest-villains/src/main/resources/version.txt", Data: []byte("v=@openapi-generator-server.version@\n")}}, false},
		"child via char reference":        {[]DependencyFile{own, {Path: "rest-villains/child/pom.xml", Data: []byte(strings.Replace(strings.Replace(propertyPOM, serverProperty, "", 1), "${openapi-generator-server.version}", "${openapi-generator-server&#46;version}", 2))}}, false},
		"child via project.properties":    {[]DependencyFile{own, {Path: "rest-villains/child/pom.xml", Data: []byte(strings.Replace(strings.Replace(propertyPOM, serverProperty, "", 1), "${openapi-generator-server.version}", "${project.properties(openapi-generator-server.version)}", 2))}}, false},
		"unrelated child pom":             {[]DependencyFile{own, {Path: "rest-villains/child/pom.xml", Data: []byte("<project><artifactId>c</artifactId></project>")}}, true},
		"resource via project.properties": {[]DependencyFile{own, {Path: "rest-villains/src/main/resources/v.txt", Data: []byte("v=${project.properties.openapi-generator-server.version}\n")}}, false},
		"readme mention":                  {[]DependencyFile{own, {Path: "README.md", Data: []byte("bump openapi-generator-server.version\n")}}, true},
		"unreadable pom":                  {[]DependencyFile{own, {Path: "x/pom.xml", Data: []byte("<!DOCTYPE x>${openapi-generator-server.version}")}}, false},
	} {
		if got := PropertyReferencesIsolated(own.Path, changes, tc.files); got != tc.want {
			t.Error(name, got)
		}
	}
	// Literal changes need nothing.
	literal := []DependencyVersionChange{{Path: own.Path, GroupID: "g", ArtifactID: "a", From: "1", To: "2"}}
	if !PropertyReferencesIsolated(own.Path, literal, []DependencyFile{own, {Path: "x.txt", Data: []byte("${a}")}}) {
		t.Fatal("literal change refused")
	}
}
