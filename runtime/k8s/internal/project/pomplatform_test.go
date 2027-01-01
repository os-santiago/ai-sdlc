package project

import (
	"os"
	"reflect"
	"strings"
	"testing"
)

// otelPOM is os-santiago/otel-example-quarkus's pom.xml (issue #1499):
// quarkus.version 3.32.1 is read by the quarkus-bom import and by
// quarkus-maven-plugin, whose groupId is ${quarkus.platform.group-id}.
func otelPOM(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile("testdata/otel-example-quarkus-pom.xml")
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

const (
	otelVersion = "<quarkus.version>3.32.1</quarkus.version>"
	otelMoved   = "<quarkus.version>3.33.5</quarkus.version>"
	otelPlugin  = "<groupId>${quarkus.platform.group-id}</groupId>\n                <artifactId>quarkus-maven-plugin</artifactId>"
)

func TestPlatformVersionMoveIsAccepted(t *testing.T) {
	base := otelPOM(t)
	changes, ok := DependencyVersionChanges("pom.xml", []byte(base), []byte(replaceOnce(t, base, otelVersion, otelMoved)))
	want := []DependencyVersionChange{
		{Path: "pom.xml", GroupID: "io.quarkus.platform", ArtifactID: "quarkus-bom", Managed: true, BOM: true, From: "3.32.1", To: "3.33.5", Property: "quarkus.version"},
		{Path: "pom.xml", GroupID: "io.quarkus.platform", ArtifactID: "quarkus-maven-plugin", Plugin: true, From: "3.32.1", To: "3.33.5", Property: "quarkus.version"},
	}
	if !ok || !reflect.DeepEqual(changes, want) {
		t.Fatalf("got %+v %v, want %+v", changes, ok, want)
	}
	for _, c := range changes {
		if !ValidDependencyVersionChange(c) {
			t.Fatalf("recorded change is not valid: %+v", c)
		}
	}
	if !OverlayNeedsPOM(changes) {
		t.Fatal("a platform move needs the candidate POM in its overlay")
	}
	artifacts, ok := DependencyOverlayArtifacts(changes)
	if got := OverlayArtifactsParam(artifacts); !ok || got != "io.quarkus.platform:quarkus-bom:3.33.5:pom\nio.quarkus.platform:quarkus-maven-plugin:3.33.5:jar" {
		t.Fatalf("overlay artifacts %q %v", got, ok)
	}
	// The tree has no other reader of quarkus.version.
	if !PropertyReferencesIsolated("pom.xml", changes, []DependencyFile{{Path: "pom.xml", Data: []byte(base)},
		{Path: "src/main/resources/application.properties", Data: []byte("quarkus.http.port=8080\n")}}) {
		t.Fatal("isolated platform property refused")
	}
	// A literal plugin groupId and pluginManagement work the same way.
	literal := replaceOnce(t, base, otelPlugin, "<groupId>io.quarkus.platform</groupId>\n                <artifactId>quarkus-maven-plugin</artifactId>")
	if _, ok := DependencyVersionChanges("pom.xml", []byte(literal), []byte(replaceOnce(t, literal, otelVersion, otelMoved))); !ok {
		t.Fatal("literal plugin groupId refused")
	}
	managed := replaceOnce(t, base, "    <build>\n        <plugins>",
		"    <build>\n        <pluginManagement><plugins><plugin><groupId>io.quarkus.platform</groupId><artifactId>quarkus-maven-plugin</artifactId><version>${quarkus.version}</version></plugin></plugins></pluginManagement>\n        <plugins>")
	changes, ok = DependencyVersionChanges("pom.xml", []byte(managed), []byte(replaceOnce(t, managed, otelVersion, otelMoved)))
	if !ok || len(changes) != 3 {
		t.Fatalf("pluginManagement reader: %+v %v", changes, ok)
	}
}

func TestOtherPlatformChangesAreRefused(t *testing.T) {
	base := otelPOM(t)
	moved := replaceOnce(t, base, otelVersion, otelMoved)
	for name, tc := range map[string]struct{ base, candidate string }{
		"move and another element":  {base, replaceOnce(t, moved, "<version>3.27.7</version>", "<version>3.27.8</version>")},
		"move and another property": {base, replaceOnce(t, moved, "<jacoco.version>0.8.15</jacoco.version>", "<jacoco.version>0.8.16</jacoco.version>")},
		"move and a plugin change":  {base, replaceOnce(t, moved, "<extensions>true</extensions>", "<extensions>false</extensions>")},
		"to a snapshot":             {base, replaceOnce(t, base, otelVersion, "<quarkus.version>3.33.5-SNAPSHOT</quarkus.version>")},
		"to a property":             {base, replaceOnce(t, base, otelVersion, "<quarkus.version>${other.version}</quarkus.version>")},
	} {
		if changes, ok := DependencyVersionChanges("pom.xml", []byte(tc.base), []byte(tc.candidate)); ok {
			t.Errorf("%s: accepted %+v", name, changes)
		}
	}
	// Shapes of the base POM that are not a platform move; the candidate
	// changes only the property.
	for name, shaped := range map[string]string{
		"reserved name not ending in .version": strings.ReplaceAll(base, "quarkus.version", "quarkus.platform.release-version"),
		"built-in namespace":                   strings.ReplaceAll(base, "quarkus.version", "maven.platform.version"),
		"also read by a dependency": replaceOnce(t, base, "<artifactId>quarkus-arc</artifactId>",
			"<artifactId>quarkus-arc</artifactId>\n            <version>${quarkus.version}</version>"),
		"read by a plugin of another group": replaceOnce(t, base, "<artifactId>maven-compiler-plugin</artifactId>\n                <version>${compiler-plugin.version}</version>",
			"<artifactId>maven-compiler-plugin</artifactId>\n                <version>${quarkus.version}</version>"),
		"read by a plugin without groupId": replaceOnce(t, base, otelPlugin, "<artifactId>quarkus-maven-plugin</artifactId>"),
		"plugin group property defined twice": replaceOnce(t, base, "<quarkus.version>",
			"<quarkus.platform.group-id>io.quarkus.platform</quarkus.platform.group-id>\n        <quarkus.version>"),
		"plugin group property overridden by a profile": replaceOnce(t, base, "</project>",
			"<profiles><profile><id>p</id><properties><quarkus.platform.group-id>io.quarkus</quarkus.platform.group-id></properties></profile></profiles>\n</project>"),
		"plugin group property of another group": replaceOnce(t, base, "<quarkus.platform.group-id>io.quarkus.platform<", "<quarkus.platform.group-id>io.quarkus<"),
		"property defined twice": replaceOnce(t, base, "<compiler-plugin.version>",
			"<quarkus.version>3.32.1</quarkus.version>\n        <compiler-plugin.version>"),
		"property defined in a profile too": replaceOnce(t, base, "</project>",
			"<profiles><profile><id>p</id><properties><quarkus.version>3.32.1</quarkus.version></properties></profile></profiles>\n</project>"),
		"read by another property": replaceOnce(t, base, "<sonar.scm.provider>git</sonar.scm.provider>",
			"<sonar.scm.provider>git</sonar.scm.provider>\n        <platform>${quarkus.version}</platform>"),
		"read by a plugin configuration": replaceOnce(t, base, "<extensions>true</extensions>",
			"<extensions>true</extensions>\n                <configuration><release>${quarkus.version}</release></configuration>"),
		"read by a profile plugin": replaceOnce(t, base, "</project>",
			"<profiles><profile><id>p</id><build><plugins><plugin><groupId>io.quarkus.platform</groupId><artifactId>quarkus-maven-plugin</artifactId><version>${quarkus.version}</version></plugin></plugins></build></profile></profiles>\n</project>"),
		"BOM without type pom":            replaceOnce(t, base, "<type>pom</type>\n", ""),
		"BOM only, no plugin":             replaceOnce(t, base, "<version>${quarkus.version}</version>\n                <extensions>", "<version>3.32.1</version>\n                <extensions>"),
		"import without BOM, plugin only": replaceOnce(t, base, "<version>${quarkus.version}</version>\n                <type>pom</type>", "<version>3.32.1</version>\n                <type>pom</type>"),
		"BOM and plugin of different groups": replaceOnce(t, base, "<groupId>io.quarkus.platform</groupId>\n                <artifactId>quarkus-bom</artifactId>",
			"<groupId>io.quarkus</groupId>\n                <artifactId>quarkus-bom</artifactId>"),
	} {
		var property, movedProperty string
		switch {
		case strings.Contains(shaped, "<quarkus.platform.release-version>3.32.1<"):
			property, movedProperty = "<quarkus.platform.release-version>3.32.1</quarkus.platform.release-version>", "<quarkus.platform.release-version>3.33.5</quarkus.platform.release-version>"
		case strings.Contains(shaped, "<maven.platform.version>3.32.1<"):
			property, movedProperty = "<maven.platform.version>3.32.1</maven.platform.version>", "<maven.platform.version>3.33.5</maven.platform.version>"
		default:
			property, movedProperty = otelVersion, otelMoved
		}
		candidate := strings.Replace(shaped, property, movedProperty, 1)
		if candidate == shaped {
			t.Fatalf("%s: no property to move", name)
		}
		if changes, ok := DependencyVersionChanges("pom.xml", []byte(shaped), []byte(candidate)); ok {
			t.Errorf("%s: accepted %+v", name, changes)
		}
	}
}

func TestPlatformProperty(t *testing.T) {
	for name, want := range map[string]bool{
		"quarkus.version": true, "kotlin.version": true, "jacoco.version": true, "quarkus.platform.version": true,
		"foo.version": true, "fooVersion": true,
		"quarkus.platform-version": false, "quarkus.package.type": false, "quarkusVersion.x": false,
		"project.version": false, "maven.version": false, "java.version": false, "os.version": false, "version": false,
	} {
		if got := platformProperty(name); got != want {
			t.Errorf("platformProperty(%q) = %v, want %v", name, got, want)
		}
	}
	// The plain property update keeps refusing the plugin namespaces.
	if versionProperty("quarkus.version") {
		t.Fatal("quarkus.version became a plain version property")
	}
}

func TestPluginChangeValidity(t *testing.T) {
	plugin := DependencyVersionChange{Path: "pom.xml", GroupID: "io.quarkus.platform", ArtifactID: "quarkus-maven-plugin", Plugin: true,
		From: "3.32.1", To: "3.33.5", Property: "quarkus.version"}
	if !ValidDependencyVersionChange(plugin) {
		t.Fatal("plugin change refused")
	}
	for name, mutate := range map[string]func(*DependencyVersionChange){
		"without property": func(c *DependencyVersionChange) { c.Property = "" },
		"managed":          func(c *DependencyVersionChange) { c.Managed = true },
		"built-in name":    func(c *DependencyVersionChange) { c.Property = "project.version" },
		"removed version":  func(c *DependencyVersionChange) { c.To = "" },
	} {
		c := plugin
		mutate(&c)
		if ValidDependencyVersionChange(c) {
			t.Errorf("%s: valid %+v", name, c)
		}
	}
	// A plain dependency may not carry a plugin-namespace property.
	dep := DependencyVersionChange{Path: "pom.xml", GroupID: "io.quarkus", ArtifactID: "quarkus-arc", From: "3.32.1", To: "3.33.5", Property: "quarkus.version"}
	if ValidDependencyVersionChange(dep) {
		t.Fatal("dependency with a quarkus.version property is valid")
	}
}
