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
	if got := TestExclusions([]string{"/bin/bash", "-c", `mvn "-Dtest=!*IT" -Dtest=\!X`}); got != nil {
		t.Fatalf("an escaped later -Dtest may override: %+v", got)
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

// A script states an exclusion only when every run of its program carries
// it, never from a comment, and never for a word the shell would expand or
// unescape (review findings on #1025).
func TestScriptExclusionsHoldForEveryRunAndOnlyLiterally(t *testing.T) {
	for script, want := range map[string][]string{
		"pytest --ignore=tests/integration; pytest tests/integration":                                nil,
		"mvn '-Dtest=!*IT' -f a/pom.xml test; v=$?; mvn '-Dtest=!*IT' -f b/pom.xml test":             {"-Dtest=!*IT"},
		"mvn '-Dtest=!*IT' -f a/pom.xml test && mvn -f b/pom.xml test":                               nil,
		"pytest # --ignore=tests/integration":                                                        nil,
		"pytest --ignore=tests/it # comment\n":                                                       {"--ignore=tests/it"},
		"mvn '-Dtest=!Foo#slow'":                                                                     {"-Dtest=!Foo#slow"},
		`SKIP=tests/integration; pytest --ignore="$SKIP"`:                                            nil,
		"pytest --ignore=$SKIP":                                                                      nil,
		`mvn '-Dtest=!Outer$InnerIT'`:                                                                {"-Dtest=!Outer$InnerIT"},
		`mvn "-Dtest=!Outer$InnerIT"`:                                                                nil,
		"CI=true pytest --ignore=tests/it; echo done":                                                {"--ignore=tests/it"},
		"pytest --ignore=tests/integration; env pytest tests/integration":                            nil,
		"pytest --ignore=tests/integration; timeout 60 python3 -m pytest tests":                      nil,
		"mvn '-Dtest=!*IT' test; ./mvnw verify":                                                      nil,
		`pytest tests/unit\ --ignore=tests/integration`:                                              nil,
		`pytest tests/unit\ x --ignore=tests/it`:                                                     nil,
		`runner=pytest; pytest --ignore=tests/integration; "$runner" tests/integration`:              nil,
		`pytest --ignore=tests/integration; env "$RUNNER" tests/integration`:                         nil,
		`pytest --ignore=tests/it; v=$?; [ $v = 0 ] || exit $v`:                                      {"--ignore=tests/it"},
		`pytest "tests/unit\" --ignore=tests/integration"`:                                           nil,
		`pytest "tests/unit\" x" --ignore=tests/it`:                                                  nil,
		"pytest --ignore=tests/integration\noutput=\"$(pytest tests/integration)\"":                  nil,
		"pytest --ignore=tests/integration; x=`pytest tests/integration`":                            nil,
		"pytest --ignore=it; sh -c 'pytest it'":                                                      nil,
		"runner=pytest\npytest --ignore=tests/integration\npython3 -m \"$runner\" tests/integration": nil,
		"mvn test '-Dtest=!*IT' -Dtest=FooIT":                                                        nil,
		"mvn test -Dtest=FooIT '-Dtest=!*IT'":                                                        {"-Dtest=!*IT"},
		"mvn test '-Dtest=!*IT' -D test=FooIT":                                                       nil,
		"pytest --ignore=tests/integration tests/integration/test_db.py":                             nil,
		"pytest --ignore=tests/integration tests":                                                    {"--ignore=tests/integration"},
		"pytest --ignore-glob=*_e2e.py tests/test_login_e2e.py":                                      nil,
	} {
		var got []string
		for _, e := range TestExclusions([]string{"sh", "-c", script}) {
			got = append(got, e.Argument)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%q: %q", script, got)
		}
	}
}

func TestQualifiedClassExclusionMatchesThePackagePath(t *testing.T) {
	e := TestExclusion{Argument: "-Dtest=!com.example.FooIT", Kind: TestClassExclusion, Patterns: []string{"com.example.FooIT"}}
	for file, want := range map[string]bool{
		"src/test/java/com/example/FooIT.java": true,
		"src/test/java/org/example/FooIT.java": false,
		"src/test/java/com/example/BarIT.java": false,
		"FooIT.java":                           false,
		"src/test/kotlin/com/example/FooIT.kt": true,
	} {
		if e.ExcludesFile(file, "") != want {
			t.Errorf("%s: want %t", file, want)
		}
	}
}
