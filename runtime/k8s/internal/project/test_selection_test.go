package project

import (
	"os"
	"reflect"
	"strings"
	"testing"
)

// The verification commands of the repository's quarkus-super-heroes
// manifests exclude tests, as an argument or inside a shell script, and
// TestExclusions derives them without any manifest field (issue #1001). The
// UI-tests manifest runs the fork's required CI tests, integration tests
// included (mvn verify per module), so it excludes none.
func TestTestExclusionsFromTheExampleManifests(t *testing.T) {
	for name, want := range map[string][]TestExclusion{
		"quarkus-super-heroes-rest-villains.project.json": {{Argument: "-Dtest=!UIResourceTests,!*IT", Kind: TestClassExclusion, Patterns: []string{"UIResourceTests", "*IT"}}},
		"quarkus-super-heroes-ui-tests.project.json":      nil,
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
	got := TestExclusions([]string{"pytest", "-q", "--ignore=tests/integration/", "--ignore-glob=*_e2e.py", "--ignore=tests/integration/", "-Dtest=Foo,!Bar#slow", "--ignore=<x>"})
	want := []TestExclusion{
		{Argument: "--ignore=tests/integration/", Kind: TestPathExclusion, Patterns: []string{"tests/integration"}},
		{Argument: "--ignore-glob=*_e2e.py", Kind: TestPathExclusion, Patterns: []string{"*_e2e.py"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("pytest (a -Dtest given to pytest states nothing): %+v", got)
	}
	got = TestExclusions([]string{"mvn", "test", "-Dtest=FooTest", "-Dtest=Foo,!Bar#slow", "-DskipITs=true", "--ignore=tests/it"})
	want = []TestExclusion{{Argument: "-Dtest=Foo,!Bar#slow", Kind: TestClassExclusion, Patterns: []string{"Bar#slow"}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("maven (an --ignore given to Maven states nothing): %+v", got)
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
	if got := ExcludedTestFiles(Verification{Command: maven}, files); !reflect.DeepEqual(got, []string{files[0], files[2]}) {
		t.Fatalf("maven: %q", got)
	}
	pytest := []string{"pytest", "--ignore=tests/integration", "--ignore-glob=*_e2e.py"}
	files = []string{"tests/integration/test_db.py", "tests/integration_more/test_x.py", "tests/unit/test_login_e2e.py", "tests/unit/test_login.py", "app/tests/integration/test_db.py"}
	if got := ExcludedTestFiles(Verification{Command: pytest}, files); !reflect.DeepEqual(got, []string{files[0], files[2]}) {
		t.Fatalf("pytest: %q", got)
	}
	// Path exclusions are stated relative to the repository root: with a
	// workingDir they are dropped, with their files (review of #1025).
	if got := VerificationTestExclusions(Verification{Command: pytest, WorkingDir: "app"}); got != nil {
		t.Fatalf("path exclusions under a workingDir: %+v", got)
	}
	if got := ExcludedTestFiles(Verification{Command: pytest, WorkingDir: "app"}, files); got != nil {
		t.Fatalf("files under a workingDir: %q", got)
	}
	if got := VerificationTestExclusions(Verification{Command: []string{"mvn", "test", "-Dtest=!*IT"}, WorkingDir: "svc"}); len(got) != 1 {
		t.Fatalf("class exclusions keep under a workingDir: %+v", got)
	}
	if got := ExcludedTestFiles(Verification{Command: []string{"go", "test", "./..."}}, files); got != nil {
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

// Failsafe reads it.test, not test: a Maven run that reaches the
// integration-test phase or a failsafe goal runs the *IT classes whatever
// -Dtest says, unless it skips integration tests (audit of #1025).
func TestClassExclusionsStopAtFailsafe(t *testing.T) {
	for command, want := range map[string]bool{
		"mvn test -Dtest=!*IT":                                  true,
		"mvn verify -Dtest=!*IT":                                false,
		"mvn install -Dtest=!*IT":                               false,
		"mvn integration-test -Dtest=!*IT":                      false,
		"mvn deploy -Dtest=!*IT":                                false,
		"mvn failsafe:integration-test -Dtest=!*IT":             false,
		"mvn verify -Dtest=!*IT -DskipITs":                      true,
		"mvn verify -Dtest=!*IT -DskipITs=true":                 true,
		"mvn verify -Dtest=!*IT -DskipTests":                    false,
		"mvn verify -Dtest=!*IT -DskipITs=true -DskipITs=false": false,
		"mvn verify -Dtest=!*IT -DskipITs=false -DskipITs":      true,
		"mvn verify -Dtest=!*IT -DskipITs=false":                false,
	} {
		if got := len(TestExclusions(strings.Fields(command))) == 1; got != want {
			t.Errorf("%q: stated %t", command, got)
		}
	}
}

// Fail closed: in a script, every command except an explicit non-runner may
// run the excluded tests, so an exclusion it does not carry is dropped; a
// selection given to a program that is not the kind's runner states nothing.
func TestOtherScriptCommandsFailClosed(t *testing.T) {
	for _, script := range []string{
		"pytest --ignore=tests/it; python -m unittest discover",
		"pytest --ignore=tests/it; tox",
		"pytest --ignore=tests/it; python3 -c 'import pytest; pytest.main()'",
		"pytest --ignore=tests/it; make test",
		"mvn test '-Dtest=!*IT'; ./gradlew test",
		"mvn test '-Dtest=!*IT'; ./build.sh",
		"mvn test '-Dtest=!*IT'; java -jar runner.jar",
		"alias t=pytest; pytest --ignore=tests/it; t tests/it",
		"pytest --ignore=tests/it; timeout 60 something",
		"pytest --ignore=tests/it; ./test",
		"pytest --ignore=tests/it; script/test",
		"pytest --ignore=tests/it; bin/echo x",
		"pytest --ignore=tests/it; ci/cat x",
		"pytest --ignore=tests/it; sed '1e pytest tests/it' f",
		"pytest --ignore=tests/it; sed 's/x/pytest tests\\/it/e' f",
		"pytest --ignore=tests/it; sed -n -e '1d' -e '2e id' f",
		"pytest --ignore=tests/it; sed --expression=e f",
		"pytest --ignore=tests/it; sed -f script.sed f",
		"pytest --ignore=tests/it; sed -nf script.sed f",
		"pytest --ignore=tests/it; sed \"$s\" f",
		"pytest --ignore=tests/it; sed",
		"pytest --ignore=tests/it; sed '1{/^<?xml/d}' \"$f\"",
		"pytest --ignore=tests/it; sed -l 5 1d f",
		"pytest --ignore=tests/it; sed --line-length 5 1d f",
		"pytest --ignore=tests/it; sed --expr=1d f",
		"pytest --ignore=tests/it; sed --fi=script.sed f",
		"pytest --ignore=tests/it; sed -e '1e id' -- --sandbox f",
		"pytest --ignore=tests/it; sed -- 's/a/b/e' f",
		"pytest --ignore=tests/it; sed -e 1d \"$f\"",
		"pytest --ignore=tests/it; sed -e 1d $f",
		"pytest --ignore=tests/it; sed 1d {-f,x.txt}",
		"pytest --ignore=tests/it; sed {-f,x.txt}",
		"pytest --ignore=tests/it; sed 1d *",
		"pytest --ignore=tests/it; sed 1d f[12]",
		"pytest --ignore=tests/it; sed -i 1d f",
		"pytest --ignore=tests/it; sed -ne 1d f",
		"pytest --ignore=tests/it; sed -e 1d -x f",
		"pytest --ignore=tests/it; sed -e '1e id' -- f",
		"pytest --ignore=tests/it; sed 's/a/b/e' -- --sandbox",
		"pytest --ignore=tests/it; sed -e '1e id' --sandbox -- f",
		"pytest --ignore=tests/it; sed --expression='s/a/b/e' --sandbox f",
		"pytest --ignore=tests/it; sed --sandbox 's/a/b/e' f",
		"pytest --ignore=tests/it; sed --sandbox -e '1e id' -- f",
		"pytest --ignore=tests/it; POSIXLY_CORRECT=1 sed '1e pytest tests/it' --sandbox /etc/passwd",
		"pytest --ignore=tests/it; sed -e 1d f -n",
		"pytest --ignore=tests/it; ./ci=integration",
		"more=tests/it/test_db.py; export PYTEST_ADDOPTS+=\"$more\"; pytest --ignore=tests/it",
		"PYTEST_ADDOPTS+=\"$more\" pytest --ignore=tests/it",
	} {
		if got := TestExclusions([]string{"sh", "-c", script}); got != nil {
			t.Errorf("%q: %+v", script, got)
		}
	}
	for _, command := range [][]string{{"make", "test", "-Dtest=!*IT"}, {"env", "mvn", "test", "-Dtest=!*IT"}, {"tox", "--ignore=tests/it"}} {
		if got := TestExclusions(command); got != nil {
			t.Errorf("%q: %+v", command, got)
		}
	}
	for _, script := range []string{
		"cd svc; echo start; pytest --ignore=tests/it; v=$?; [ $v = 0 ] || exit $v",
		"python3 -m pytest --ignore=tests/it",
		"pytest --ignore=tests/it; sed -e '1{/^<?xml/d}' -- \"$f\"",
		"pytest --ignore=tests/it; sed --sandbox -e 1d -- \"$f\"",
		"pytest --ignore=tests/it; sed -n -s -z -E -r -u -b -e 1d f.txt",
		"pytest --ignore=tests/it; sed --expression=1d -- \"$f\"",
		"pytest --ignore=tests/it; sed 1d -- --version",
		"pytest --ignore=tests/it; sed -n -e '1d' f",
		"./mvnw test '-Dtest=!*IT'; echo done",
	} {
		if got := TestExclusions([]string{"sh", "-c", script}); len(got) != 1 {
			t.Errorf("%q: %+v", script, got)
		}
	}
}

// Runner option variables can override a selection, so any assignment or
// export of them drops every exclusion, in the command and in the manifest
// env; a positional pytest path that leaves the invocation directory drops
// it too.
func TestRunnerOptionsAndOutsidePathsDropExclusions(t *testing.T) {
	for _, command := range [][]string{
		{"env", "PYTEST_ADDOPTS=tests/it", "pytest", "--ignore=tests/it"},
		{"sh", "-c", "PYTEST_ADDOPTS=tests/it pytest --ignore=tests/it"},
		{"sh", "-c", "export MAVEN_ARGS=-Dtest=FooIT; mvn test '-Dtest=!*IT'"},
		{"sh", "-c", "MAVEN_OPTS=x; export MAVEN_OPTS; mvn test '-Dtest=!*IT'"},
		{"sh", "-c", "PYTEST_ADDOPTS+=' tests/it'; pytest --ignore=tests/it"},
		{"sh", "-c", "export MAVEN_ARGS+=-Dtest=FooIT; mvn test '-Dtest=!*IT'"},
		{"sh", "-c", "MAVEN_CONFIG=/tmp/cfg mvn test '-Dtest=!*IT'"},
		{"env", "MAVEN_CONFIG=/tmp/cfg", "mvn", "test", "-Dtest=!*IT"},
		{"pytest", "--ignore=tests/it", "/repo/tests/it/test_db.py"},
		{"pytest", "--ignore=tests/it", "../svc/tests/it"},
		{"pytest", "--ignore=tests/it", "tests/../tests/it/test_db.py"},
	} {
		if got := TestExclusions(command); got != nil {
			t.Errorf("%q: %+v", command, got)
		}
	}
	v := Verification{Command: []string{"mvn", "test", "-Dtest=!*IT"}}
	if len(VerificationTestExclusions(v)) != 1 {
		t.Fatal("plain verification lost its exclusion")
	}
	v.Env = map[string]string{"MAVEN_CONFIG": "/tmp/cfg"}
	if VerificationTestExclusions(v) != nil {
		t.Fatal("manifest env MAVEN_CONFIG kept the exclusion")
	}
	v.Env = map[string]string{"MAVEN_ARGS": "-Dtest=FooIT"}
	if VerificationTestExclusions(v) != nil || ExcludedTestFiles(v, []string{"src/test/java/FooIT.java"}) != nil {
		t.Fatal("manifest env MAVEN_ARGS kept the exclusion")
	}
}

// An --ignore-glob matches with pytest's fnmatch semantics anchored at the
// invocation directory (no base-name fallback), and a script that changes
// directory names no changed file.
func TestIgnoreGlobAnchorsAtTheInvocationDirectory(t *testing.T) {
	e := TestExclusion{Argument: "--ignore-glob=tests/e2e_*.py", Kind: TestPathExclusion, Patterns: []string{"tests/e2e_*.py"}}
	for file, want := range map[string]bool{
		"tests/e2e_login.py":       true,
		"tests/sub/e2e_login.py":   false,
		"other/tests/e2e_login.py": false,
		"svc/tests/e2e_login.py":   false,
		"tests/e2e_dir/test_x.py":  true,
	} {
		if e.ExcludesFile(file, "") != want {
			t.Errorf("%s: want %t", file, want)
		}
	}
	star := TestExclusion{Argument: "--ignore-glob=*_e2e.py", Kind: TestPathExclusion, Patterns: []string{"*_e2e.py"}}
	if !star.ExcludesFile("svc/tests/unit/test_login_e2e.py", "svc") || star.ExcludesFile("svc/tests/test_login.py", "svc") {
		t.Fatal("a leading * crosses directories as in fnmatch")
	}
	cd := Verification{Command: []string{"sh", "-c", "cd svc && pytest --ignore=tests/it"}}
	if VerificationTestExclusions(cd) != nil || ExcludedTestFiles(cd, []string{"svc/tests/it/test_db.py", "tests/it/test_db.py"}) != nil {
		t.Fatal("a script that changes directory kept a path exclusion or named files")
	}
	cdMaven := Verification{Command: []string{"sh", "-c", "cd svc && mvn test '-Dtest=!*IT'"}}
	if len(VerificationTestExclusions(cdMaven)) != 1 || ExcludedTestFiles(cdMaven, []string{"svc/src/test/java/FooIT.java"}) != nil {
		t.Fatal("a class exclusion after cd: stated, but names no file")
	}
}

// python -m pytest counts only with flag-only interpreter options before -m,
// and an --ignore-glob covers what lies under a directory it matches
// (review of #1025).
func TestPythonModeAndGlobDirectories(t *testing.T) {
	for command, want := range map[string]bool{
		"python3 -m pytest --ignore=tests/it":                true,
		"/usr/bin/python3 -B -u -m pytest --ignore=tests/it": true,
		"python3 -c import -m pytest --ignore=tests/it":      false,
		"python3 script.py -m pytest --ignore=tests/it":      false,
		"python3 -W ignore -m pytest --ignore=tests/it":      false,
		"pytest --ignore-glob=tests/it tests/it/test_db.py":  false,
	} {
		if got := len(TestExclusions(strings.Fields(command))) == 1; got != want {
			t.Errorf("%q: stated %t", command, got)
		}
	}
	e := TestExclusion{Argument: "--ignore-glob=tests/i*", Kind: TestPathExclusion, Patterns: []string{"tests/i*"}}
	if !e.ExcludesFile("tests/it/test_db.py", "") || !e.ExcludesFile("tests/it/sub/test_x.py", "") || e.ExcludesFile("tests/unit/test_x.py", "") {
		t.Fatal("glob directory pruning")
	}
}
