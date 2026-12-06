package project

import (
	"os"
	"reflect"
	"testing"
)

// The verification commands of the repository's quarkus-super-heroes
// manifests exclude tests, as an argument or inside a shell script, and
// TestExclusions derives them without any manifest field (issue #1001).
func TestTestExclusionsFromTheExampleManifests(t *testing.T) {
	for name, want := range map[string][]TestExclusion{
		"quarkus-super-heroes-rest-villains.project.json": {{Argument: "-Dtest=!UIResourceTests,!*IT", Kind: TestClassExclusion, Patterns: []string{"UIResourceTests", "*IT"}}},
		"quarkus-super-heroes-ui-tests.project.json":      {{Argument: "-Dtest=!*IT", Kind: TestClassExclusion, Patterns: []string{"*IT"}}},
	} {
		raw, err := os.ReadFile("../../../../examples/" + name)
		if err != nil {
			t.Fatal(err)
		}
		m, err := ParseManifest(raw)
		if err != nil {
			t.Fatal(name, err)
		}
		if got := TestExclusions(m.Verification.Command); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

func TestTestExclusionsRecognizeOnlyExclusionSyntax(t *testing.T) {
	got := TestExclusions([]string{"pytest", "-q", "--ignore=tests/integration/", "--ignore-glob=*_e2e.py", "--ignore=tests/integration/", "-Dtest=FooTest", "-Dtest=Foo,!Bar#slow", "-DskipITs=true", "--ignore=<x>"})
	want := []TestExclusion{
		{Argument: "--ignore=tests/integration/", Kind: TestPathExclusion, Patterns: []string{"tests/integration"}},
		{Argument: "--ignore-glob=*_e2e.py", Kind: TestPathExclusion, Patterns: []string{"*_e2e.py"}},
		{Argument: "-Dtest=Foo,!Bar#slow", Kind: TestClassExclusion, Patterns: []string{"Bar#slow"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v", got)
	}
	for _, command := range [][]string{{"go", "test", "./..."}, {"mvn", "test"}, {"sh", "-c", "go test ./..."}, {"echo", "-c", "mvn '-Dtest=!*IT'"}} {
		if got := TestExclusions(command); got != nil {
			t.Errorf("%q: %+v", command, got)
		}
	}
	if got := TestExclusions([]string{"/bin/bash", "-c", `mvn "-Dtest=!*IT";mvn -Dtest=\!X`}); len(got) != 1 || got[0].Argument != "-Dtest=!*IT" {
		t.Fatalf("shell script: %+v", got)
	}
}

func TestExcludedTestFiles(t *testing.T) {
	maven := []string{"mvn", "-f", "rest-villains/pom.xml", "test", "-Dtest=!UIResourceTests,!*IT,!Slow#case"}
	files := []string{
		"rest-villains/src/test/java/io/quarkus/sample/superheroes/villain/rest/VillainResourceIT.java",
		"rest-villains/src/test/java/io/quarkus/sample/superheroes/villain/rest/VillainResourceTests.java",
		"rest-villains/src/test/kotlin/UIResourceTests.kt",
		"rest-villains/src/test/java/Slow.java",
		"rest-villains/src/main/java/ITConfig.java",
		"rest-villains/src/test/resources/VillainIT.sql",
	}
	if got := ExcludedTestFiles(maven, "", files); !reflect.DeepEqual(got, []string{files[0], files[2]}) {
		t.Fatalf("maven: %q", got)
	}
	pytest := []string{"pytest", "--ignore=tests/integration", "--ignore-glob=*_e2e.py"}
	files = []string{"app/tests/integration/test_db.py", "app/tests/integration_more/test_x.py", "app/tests/unit/test_login_e2e.py", "app/tests/unit/test_login.py", "tests/integration/test_db.py"}
	if got := ExcludedTestFiles(pytest, "app", files); !reflect.DeepEqual(got, []string{files[0], files[2]}) {
		t.Fatalf("pytest: %q", got)
	}
	if got := ExcludedTestFiles([]string{"go", "test", "./..."}, "", files); got != nil {
		t.Fatalf("no exclusions: %q", got)
	}
}
