package project

import (
	"strings"
	"testing"
)

func TestPlatformDependenciesOfTheOtelPOM(t *testing.T) {
	moved := replaceOnce(t, otelPOM(t), otelVersion, otelMoved)
	list, ok := PlatformDependencies([]byte(moved))
	if !ok || !ValidPlatformDependenciesParam(list) {
		t.Fatalf("no list: %q", list)
	}
	t.Log("\n" + list)
	lines := strings.Split(list, "\n")
	if lines[0] != "bom:io.quarkus.platform:quarkus-bom:3.33.5" {
		t.Fatal(lines[0])
	}
	for _, want := range []string{"dep:io.quarkus:quarkus-arc:jar:-:compile:-", "dep:io.quarkus:quarkus-junit5:jar:-:test:-",
		"dep:org.assertj:assertj-core:jar:-:test:3.27.7", "dep:org.mockito:mockito-core:jar:-:test:5.23.0"} {
		if !strings.Contains("\n"+list+"\n", "\n"+want+"\n") {
			t.Errorf("missing %s", want)
		}
	}
	// Nothing of the build section: no plugin is listed.
	if strings.Contains(list, "plugin") {
		t.Fatal("plugin in the list")
	}
}

func TestPlatformDependenciesRefuseWhatTheyCannotRead(t *testing.T) {
	base := replaceOnce(t, otelPOM(t), otelVersion, otelMoved)
	for name, pom := range map[string]string{
		"system scope":        replaceOnce(t, base, "<version>3.27.7</version>", "<version>3.27.7</version><scope>system</scope>"),
		"unresolved property": replaceOnce(t, base, "<version>3.27.7</version>", "<version>${assertj.version}</version>"),
		"built-in property":   replaceOnce(t, base, "<version>3.27.7</version>", "<version>${project.version}</version>"),
		"snapshot":            replaceOnce(t, base, "<version>3.27.7</version>", "<version>3.27.8-SNAPSHOT</version>"),
		"no BOM":              replaceOnce(t, base, "<scope>import</scope>", "<scope>compile</scope>"),
		"not XML":             "<project>",
	} {
		if list, ok := PlatformDependencies([]byte(pom)); ok {
			t.Errorf("%s: %q", name, list)
		}
	}
	// A version read from a once-defined property is resolved.
	prop := replaceOnce(t, replaceOnce(t, base, "<version>3.27.7</version>", "<version>${assertj.version}</version>"),
		"<jacoco.version>", "<assertj.version>3.27.7</assertj.version>\n        <jacoco.version>")
	if list, ok := PlatformDependencies([]byte(prop)); !ok || !strings.Contains(list, "dep:org.assertj:assertj-core:jar:-:test:3.27.7") {
		t.Fatalf("property version: %q %v", list, ok)
	}
}

func TestPlatformDependenciesParamGrammar(t *testing.T) {
	for _, s := range []string{"", "bom:g:a:1", "bom:g:a:1\ndep:g:b:jar:-:compile:-", "bom:g:a:1\ndep:g:b:test-jar:tests:test:2.0",
		"bom:g:a:1" + strings.Repeat("\ndep:g:b:jar:-:compile:-", 0)} {
		if !ValidPlatformDependenciesParam(s) {
			t.Errorf("refused %q", s)
		}
	}
	many := []string{"bom:g:a:1"}
	for i := 1; i < MaxPlatformDependencies; i++ {
		many = append(many, "dep:g:b"+strings.Repeat("x", i%100)+string(rune('a'+i%26))+":jar:-:compile:-")
	}
	for _, s := range []string{
		"dep:g:b:jar:-:compile:-", "bom:g:a:1\nbom:g:a:1", "bom:g:a:1\n", "bom:g:a:1-SNAPSHOT", "bom:g:a:1.0-20240101.123456-7",
		"bom:g:a:${v}", "bom:g:a:1\ndep:g:b:jar:-:system:-", "bom:g:a:1\ndep:g:b:Jar:-:compile:-", "bom:g:a:1\nplugin:g:p:1",
		"bom:g:a:1\ndep:g:b:jar:-:compile:[1,2)", "bom:g:a:1\ndep:-g:b:jar:-:compile:-", "bom:g:a:1 \n",
		strings.Join(append(many, "dep:g:last:jar:-:compile:-"), "\n"),
	} {
		if ValidPlatformDependenciesParam(s) {
			t.Errorf("accepted %q", s)
		}
	}
}
