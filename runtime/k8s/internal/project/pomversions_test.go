package project

import (
	"strings"
	"testing"
)

// basePOM is a module POM with a managed and a direct dependency, a plugin
// and a property, in the Maven namespace.
const basePOM = `<?xml version="1.0" encoding="UTF-8"?>
<project xmlns="http://maven.apache.org/POM/4.0.0" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance">
  <modelVersion>4.0.0</modelVersion>
  <groupId>io.example</groupId>
  <artifactId>rest-villains</artifactId>
  <version>1.0.0-SNAPSHOT</version>
  <properties>
    <quarkus.version>3.15.1</quarkus.version>
  </properties>
  <dependencyManagement>
    <dependencies>
      <dependency>
        <groupId>io.quarkus.platform</groupId>
        <artifactId>quarkus-bom</artifactId>
        <version>${quarkus.version}</version>
        <type>pom</type>
        <scope>import</scope>
      </dependency>
      <dependency>
        <groupId>org.apache.commons</groupId>
        <artifactId>commons-lang3</artifactId>
        <version>3.12.0</version>
      </dependency>
    </dependencies>
  </dependencyManagement>
  <dependencies>
    <!-- text processing -->
    <dependency>
      <groupId>org.apache.commons</groupId>
      <artifactId>commons-text</artifactId>
      <version>1.9</version>
    </dependency>
    <dependency>
      <groupId>io.quarkus</groupId>
      <artifactId>quarkus-junit5</artifactId>
      <scope>test</scope>
    </dependency>
  </dependencies>
  <build>
    <plugins>
      <plugin>
        <groupId>org.apache.maven.plugins</groupId>
        <artifactId>maven-surefire-plugin</artifactId>
        <version>3.2.5</version>
      </plugin>
    </plugins>
  </build>
</project>
`

func versionChanges(t *testing.T, candidate string) ([]DependencyVersionChange, bool) {
	t.Helper()
	return DependencyVersionChanges("rest-villains/pom.xml", []byte(basePOM), []byte(candidate))
}

func replaceOnce(t *testing.T, s, old, new string) string {
	t.Helper()
	if !strings.Contains(s, old) {
		t.Fatalf("fixture does not contain %q", old)
	}
	return strings.Replace(s, old, new, 1)
}

func TestDependencyVersionUpdatesAreAccepted(t *testing.T) {
	commonsText := "<artifactId>commons-text</artifactId>\n      <version>1.9</version>"
	for name, tc := range map[string]struct {
		candidate string
		want      []DependencyVersionChange
	}{
		"version change": {
			replaceOnce(t, basePOM, commonsText, "<artifactId>commons-text</artifactId>\n      <version>1.10.0</version>"),
			[]DependencyVersionChange{{Path: "rest-villains/pom.xml", GroupID: "org.apache.commons", ArtifactID: "commons-text", From: "1.9", To: "1.10.0"}},
		},
		"version removal": {
			replaceOnce(t, basePOM, commonsText, "<artifactId>commons-text</artifactId>"),
			[]DependencyVersionChange{{Path: "rest-villains/pom.xml", GroupID: "org.apache.commons", ArtifactID: "commons-text", From: "1.9", To: ""}},
		},
		"managed version change": {
			replaceOnce(t, basePOM, "<version>3.12.0</version>", "<version>3.18.0</version>"),
			[]DependencyVersionChange{{Path: "rest-villains/pom.xml", GroupID: "org.apache.commons", ArtifactID: "commons-lang3", Managed: true, From: "3.12.0", To: "3.18.0"}},
		},
		"managed property to literal": {
			replaceOnce(t, basePOM, "<version>${quarkus.version}</version>", "<version>3.15.2</version>"),
			[]DependencyVersionChange{{Path: "rest-villains/pom.xml", GroupID: "io.quarkus.platform", ArtifactID: "quarkus-bom", Managed: true, BOM: true, From: "${quarkus.version}", To: "3.15.2"}},
		},
		"two changes, sorted direct first": {
			replaceOnce(t, replaceOnce(t, basePOM, "<version>3.12.0</version>", "<version>3.18.0</version>"), "<version>1.9</version>", "<version>1.10.0.Final</version>"),
			[]DependencyVersionChange{
				{Path: "rest-villains/pom.xml", GroupID: "org.apache.commons", ArtifactID: "commons-text", From: "1.9", To: "1.10.0.Final"},
				{Path: "rest-villains/pom.xml", GroupID: "org.apache.commons", ArtifactID: "commons-lang3", Managed: true, From: "3.12.0", To: "3.18.0"},
			},
		},
		"whitespace and comments only": {
			strings.ReplaceAll(replaceOnce(t, basePOM, "<!-- text processing -->", "<!-- text processing, CVE-2022-42889 -->"), "\n      ", "\r\n\t\t"),
			[]DependencyVersionChange{},
		},
		"version moved within the dependency and padded": {
			replaceOnce(t, basePOM, "<groupId>org.apache.commons</groupId>\n      <artifactId>commons-text</artifactId>\n      <version>1.9</version>",
				"<version> 1.10.0 </version><groupId>org.apache.commons</groupId>\n      <artifactId>commons-text</artifactId>"),
			[]DependencyVersionChange{{Path: "rest-villains/pom.xml", GroupID: "org.apache.commons", ArtifactID: "commons-text", From: "1.9", To: "1.10.0"}},
		},
		"cdata version": {
			replaceOnce(t, basePOM, "<version>1.9</version>", "<version><![CDATA[1.10.0]]></version>"),
			[]DependencyVersionChange{{Path: "rest-villains/pom.xml", GroupID: "org.apache.commons", ArtifactID: "commons-text", From: "1.9", To: "1.10.0"}},
		},
		"comment inside a value": {
			replaceOnce(t, basePOM, "<version>3.2.5</version>", "<version>3.2.<!-- pinned -->5</version>"),
			[]DependencyVersionChange{},
		},
		"bom property value": {
			replaceOnce(t, basePOM, "<quarkus.version>3.15.1</quarkus.version>", "<quarkus.version>3.15.2</quarkus.version>"),
			[]DependencyVersionChange{{Path: "rest-villains/pom.xml", GroupID: "io.quarkus.platform", ArtifactID: "quarkus-bom", Managed: true, BOM: true, From: "3.15.1", To: "3.15.2", Property: "quarkus.version"}},
		},
		"no declaration": {
			replaceOnce(t, basePOM, `<?xml version="1.0" encoding="UTF-8"?>`+"\n", ""),
			[]DependencyVersionChange{},
		},
	} {
		got, ok := versionChanges(t, tc.candidate)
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

func TestOtherKeyFileChangesAreNotVersionUpdates(t *testing.T) {
	commonsText := "<artifactId>commons-text</artifactId>\n      <version>1.9</version>"
	added := "<dependency>\n      <groupId>org.apache.commons</groupId>\n      <artifactId>commons-io</artifactId>\n      <version>2.16.1</version>\n    </dependency>\n  </dependencies>\n  <build>"
	for name, candidate := range map[string]string{
		"groupId change":               replaceOnce(t, basePOM, "<groupId>org.apache.commons</groupId>\n      <artifactId>commons-text</artifactId>", "<groupId>org.apache.common</groupId>\n      <artifactId>commons-text</artifactId>"),
		"artifactId change":            replaceOnce(t, basePOM, commonsText, "<artifactId>commons-text2</artifactId>\n      <version>1.10.0</version>"),
		"scope added":                  replaceOnce(t, basePOM, commonsText, commonsText+"\n      <scope>test</scope>"),
		"classifier added":             replaceOnce(t, basePOM, commonsText, commonsText+"<classifier>x</classifier>"),
		"added dependency":             replaceOnce(t, basePOM, "</dependency>\n  </dependencies>\n  <build>", "</dependency>\n    "+added),
		"removed dependency":           replaceOnce(t, basePOM, "<dependency>\n      <groupId>org.apache.commons</groupId>\n      <artifactId>commons-text</artifactId>\n      <version>1.9</version>\n    </dependency>", ""),
		"version pinned where managed": replaceOnce(t, basePOM, "<artifactId>quarkus-junit5</artifactId>", "<artifactId>quarkus-junit5</artifactId><version>3.15.1</version>"),
		"plugin version":               replaceOnce(t, basePOM, "<version>3.2.5</version>", "<version>3.5.0</version>"),
		"project version":              replaceOnce(t, basePOM, "<version>1.0.0-SNAPSHOT</version>", "<version>1.0.1-SNAPSHOT</version>"),
		"property introduced":          replaceOnce(t, basePOM, "<version>1.9</version>", "<version>${commons.version}</version>"),
		"snapshot":                     replaceOnce(t, basePOM, "<version>1.9</version>", "<version>1.10.0-SNAPSHOT</version>"),
		"lower-case snapshot":          replaceOnce(t, basePOM, "<version>1.9</version>", "<version>1.10.0-snapshot</version>"),
		"range":                        replaceOnce(t, basePOM, "<version>1.9</version>", "<version>[1.10.0,)</version>"),
		"list":                         replaceOnce(t, basePOM, "<version>1.9</version>", "<version>1.10.0,1.11.0</version>"),
		"latest":                       replaceOnce(t, basePOM, "<version>1.9</version>", "<version>LATEST</version>"),
		"release":                      replaceOnce(t, basePOM, "<version>1.9</version>", "<version>RELEASE</version>"),
		"empty version":                replaceOnce(t, basePOM, "<version>1.9</version>", "<version></version>"),
		"version with attribute":       replaceOnce(t, basePOM, "<version>1.9</version>", `<version combine.self="override">1.10.0</version>`),
		"version with child":           replaceOnce(t, basePOM, "<version>1.9</version>", "<version><v>1.10.0</v></version>"),
		"two versions":                 replaceOnce(t, basePOM, "<version>1.9</version>", "<version>1.10.0</version><version>1.10.0</version>"),
		"dependency attribute":         replaceOnce(t, basePOM, "<dependency>\n      <groupId>org.apache.commons</groupId>\n      <artifactId>commons-text", "<dependency a=\"b\">\n      <groupId>org.apache.commons</groupId>\n      <artifactId>commons-text"),
		"doctype":                      replaceOnce(t, basePOM, "<project ", "<!DOCTYPE project [<!ENTITY v \"1.10.0\">]>\n<project "),
		"entity reference":             replaceOnce(t, basePOM, "<version>1.9</version>", "<version>&v;</version>"),
		"processing instruction":       replaceOnce(t, basePOM, "<modelVersion>", "<?m2e ignore?><modelVersion>"),
		"other encoding":               replaceOnce(t, basePOM, `encoding="UTF-8"`, `encoding="ISO-8859-1"`),
		"double hyphen in a comment":   replaceOnce(t, basePOM, "<!-- text processing -->", "<!-- a -- b -->"),
		// Only the whitespace Java's String.trim removes is ignored.
		"nbsp in a value":           replaceOnce(t, basePOM, "<version>3.2.5</version>", "<version>3.2.5&#xA0;</version>"),
		"next line in a value":      replaceOnce(t, basePOM, "<scope>test</scope>", "<scope>test&#x85;</scope>"),
		"line separator in a value": replaceOnce(t, basePOM, "<artifactId>maven-surefire-plugin</artifactId>", "<artifactId>&#x2028;maven-surefire-plugin</artifactId>"),
		"ideographic space node":    replaceOnce(t, basePOM, "<!-- text processing -->", "&#x3000;"),
		"em space node":             replaceOnce(t, basePOM, "<modelVersion>", "&#x2003;<modelVersion>"),
		"nbsp node":                 replaceOnce(t, basePOM, "<!-- text processing -->", "&#xA0;"),
		"nbsp in a new version":     replaceOnce(t, basePOM, "<version>1.9</version>", "<version>1.10.0&#xA0;</version>"),
		// Maven reads names without namespaces: a prefixed element is
		// another element, whatever the prefix is bound to.
		"prefixed plugin":          replaceOnce(t, replaceOnce(t, basePOM, "<plugin>", `<p:plugin xmlns:p="http://maven.apache.org/POM/4.0.0">`), "</plugin>", "</p:plugin>"),
		"prefixed project ns":      replaceOnce(t, basePOM, `xmlns:xsi=`, `xmlns:m="http://maven.apache.org/POM/4.0.0" xmlns:xsi=`),
		"timestamped snapshot":     replaceOnce(t, basePOM, "<version>1.9</version>", "<version>1.10.0-20240101.123456-7</version>"),
		"version split by comment": replaceOnce(t, basePOM, "<version>1.9</version>", "<version>1.<!-- x -->10.0</version>"),
		"version split by cdata":   replaceOnce(t, basePOM, "<version>1.9</version>", "<version>1.<![CDATA[10.0]]></version>"),
		"xml:space":                replaceOnce(t, basePOM, "<artifactId>maven-surefire-plugin</artifactId>", `<artifactId xml:space="preserve">maven-surefire-plugin</artifactId>`),
		"namespace change":         replaceOnce(t, basePOM, `xmlns="http://maven.apache.org/POM/4.0.0"`, `xmlns="http://maven.apache.org/POM/4.1.0"`),
		"second root":              basePOM + "<project/>\n",
		"truncated":                basePOM[:len(basePOM)-12],
		"not xml":                  "version=1.10.0\n",
		"text in dependencies":     replaceOnce(t, basePOM, "<!-- text processing -->", "text"),
		"text around a comment":    replaceOnce(t, basePOM, "<version>3.2.5</version>", "<version>3.2. <!-- -->5</version>"),
		"profile dependency":       replaceOnce(t, basePOM, "<build>", "<profiles><profile><dependencies><dependency><groupId>a</groupId><artifactId>b</artifactId><version>2</version></dependency></dependencies></profile></profiles><build>"),
	} {
		if got, ok := versionChanges(t, candidate); ok {
			t.Fatalf("%s: accepted as a version update: %v", name, got)
		}
	}
}

func TestVersionUpdatesNeedReadableBaseAndProjectScope(t *testing.T) {
	updated := strings.Replace(basePOM, "<version>1.9</version>", "<version>1.10.0</version>", 1)
	for name, base := range map[string]string{
		"doctype in base": strings.Replace(basePOM, "<project ", "<!DOCTYPE project>\n<project ", 1),
		"empty base":      "",
	} {
		if _, ok := DependencyVersionChanges("pom.xml", []byte(base), []byte(updated)); ok {
			t.Fatal("accepted with", name)
		}
	}
	for _, file := range []string{"build.gradle", "../pom.xml", "pom.xml.bak"} {
		if _, ok := DependencyVersionChanges(file, []byte(basePOM), []byte(updated)); ok {
			t.Fatal("accepted path", file)
		}
	}
	// A foreign-namespaced dependencies element is not the project's.
	foreign := strings.Replace(basePOM, "<dependencies>\n    <!--", `<x:dependencies xmlns:x="urn:x">`+"\n    <!--", 1)
	foreign = strings.Replace(foreign, "</dependencies>\n  <build>", "</x:dependencies>\n  <build>", 1)
	foreignUpdated := strings.Replace(foreign, "<version>1.9</version>", "<version>1.10.0</version>", 1)
	if _, ok := DependencyVersionChanges("pom.xml", []byte(foreign), []byte(foreignUpdated)); ok {
		t.Fatal("accepted a foreign-namespaced section")
	}
	if _, ok := DependencyVersionChanges("pom.xml", []byte(foreign), []byte(foreign)); !ok {
		t.Fatal("an unchanged foreign section is refused")
	}
}

func TestVersionUpdatesAreBounded(t *testing.T) {
	var base, candidate strings.Builder
	base.WriteString("<project><dependencies>")
	candidate.WriteString("<project><dependencies>")
	for i := 0; i <= MaxDependencyVersionChanges; i++ {
		dep := "<dependency><groupId>g</groupId><artifactId>a" + strings.Repeat("x", i) + "</artifactId><version>"
		base.WriteString(dep + "1</version></dependency>")
		candidate.WriteString(dep + "2</version></dependency>")
	}
	base.WriteString("</dependencies></project>")
	candidate.WriteString("</dependencies></project>")
	if got, ok := DependencyVersionChanges("pom.xml", []byte(base.String()), []byte(candidate.String())); ok {
		t.Fatal("accepted more than the bound", len(got))
	}
	// Many text fragments around comments are joined once, not copied per
	// fragment, and still read as one value.
	fragments := "<project><v>" + strings.Repeat("<!-- -->1", 30000) + "</v></project>"
	if n, err := parsePOM([]byte(fragments)); err != nil || n.children[0].children[0].text != strings.Repeat("1", 30000) {
		t.Fatal("fragments", err)
	}
	for _, bad := range []string{"<project><a></b></project>", "<project></a></project>", "<project><p:a></a></project>"} {
		if _, err := parsePOM([]byte(bad)); err == nil {
			t.Fatal("accepted mismatched end elements", bad)
		}
	}
	deep := strings.Repeat("<a>", maxPOMDepth+1) + strings.Repeat("</a>", maxPOMDepth+1)
	if _, err := parsePOM([]byte(deep)); err == nil {
		t.Fatal("accepted a deep document")
	}
	if _, err := parsePOM([]byte("<project>" + strings.Repeat(" ", maxPOMBytes) + "</project>")); err == nil {
		t.Fatal("accepted a large document")
	}
}

func TestReleaseVersions(t *testing.T) {
	for _, v := range []string{"1", "1.10.0", "2.3.0.Final", "1.0.0-M1", "33.3.1-jre", "1.2.3+build.4", "9_1"} {
		if !ReleaseVersion(v) {
			t.Fatal("refused", v)
		}
	}
	for _, v := range []string{"", "v1.0", "1.0-20240101.123456-7", "2.3-20991231.235959-12", "1.0-SNAPSHOT", "${v}", "[1,2)", "1,2", "LATEST", "release", "1 0", strings.Repeat("1", 65)} {
		if ReleaseVersion(v) {
			t.Fatal("accepted", v)
		}
	}
}

func TestVersionUpdatableKeyFiles(t *testing.T) {
	v := *withDependencies().Verification
	for file, want := range map[string]bool{"pom.xml": true, "rest-villains/pom.xml": true, ".mvn/maven.config": false, "mvnw": false, "src/A.java": false} {
		if v.VersionUpdatable(file) != want {
			t.Fatal(file, !want)
		}
	}
	// The manifest's own harness globs win: such a pom.xml stays harness.
	v.HarnessGlobs = []string{"pom.xml"}
	if v.VersionUpdatable("pom.xml") || !v.VersionUpdatable("rest-villains/pom.xml") || !v.MatchesHarness("rest-villains/pom.xml") {
		t.Fatal("harness globs")
	}
	if generic().Verification.VersionUpdatable("pom.xml") {
		t.Fatal("a manifest without dependencies has version-updatable files")
	}
}

func TestDependencyOverlayKey(t *testing.T) {
	base, candidate := strings.Repeat("a", 64), strings.Repeat("b", 64)
	key, ok := DependencyOverlayKey(base, candidate)
	// tools/test_dependency_cache_install.py checks the same vector.
	const want = "e77f88404d848baa489e3c7d4e5fd460bd753434c762d24599736228f4857ad4"
	if !ok || key != want {
		t.Fatal("overlay key changed:", key)
	}
	if again, _ := DependencyOverlayKey(candidate, base); again == key {
		t.Fatal("overlay key ignores the order")
	}
	for _, pair := range [][2]string{{base, base}, {"", candidate}, {base, "B" + candidate[1:]}} {
		if _, ok := DependencyOverlayKey(pair[0], pair[1]); ok {
			t.Fatal("accepted", pair)
		}
	}
	claim := DependencyOverlayClaimName(key)
	if claim != "deps-overlay-"+key || !ValidDependencyOverlayClaimName(claim) || ValidDependencyClaimName(claim) ||
		ValidDependencyOverlayClaimName(DependencyClaimName(key)) || DependencyOverlayClaimName("x") != "" {
		t.Fatal("claim name", claim)
	}
}

func TestDependencyOverlayPath(t *testing.T) {
	m := withDependencies()
	m.Verification.Dependencies.OverlayPath = "/deps-overlay"
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(m.Canonical()), `"keyGlobs":["**/pom.xml",".mvn/**","mvnw"],"overlayPath":"/deps-overlay"}`) {
		t.Fatal("overlayPath must be bound into the canonical form", string(m.Canonical()))
	}
	parsed, err := ParseManifest(m.Canonical())
	if err != nil || parsed.Digest() != m.Digest() || parsed.Digest() == withDependencies().Digest() {
		t.Fatal("round trip", err)
	}
	for _, bad := range []string{"/deps", "/deps/overlay", "/", "relative", "/tmp/overlay", "/workspaces/o"} {
		m.Verification.Dependencies.OverlayPath = bad
		if m.Validate() == nil {
			t.Fatal("accepted overlay path", bad)
		}
	}
	m.Verification.Dependencies.CachePath, m.Verification.Dependencies.OverlayPath = "/opt/deps/base", "/opt/deps"
	if m.Validate() == nil {
		t.Fatal("accepted a cache under the overlay")
	}
}
