package checkretry

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// Real job logs of the failures that motivated table v3 (issues #1589 and
// #1502), excerpted verbatim from the GitHub Actions job logs: the failed
// step's "##[group]Run " line through its "##[error]" annotation (a few
// unrelated lines of the step's input block are left out where noted).
//
//   - otel-16-maven-central-429.log: os-santiago/otel-example-quarkus run
//     50723058780 attempt 1, job "test (21)" (PR #16, demo v2 run 6): Maven
//     Central answered 429 for maven-clean-plugin. A manual re-run passed.
//   - otel-11-maven-central-429.log: the same repository's run 50572797222
//     attempt 1, job "build" (PR #11): the same 429 (#1502's comment).
//   - otel-7-docker-build-maven-429.log: run 50471720777, job
//     "docker-build" (PR #7): Maven Central's 429 inside a BuildKit step
//     ("HTTP Status: 429"), which then reports every managed dependency
//     version missing. The step's Docker info block is left out.
//   - quarkus-116-codeql-autobuild-wget.log: os-santiago/quarkus-super-heroes
//     run 50433473963, job "Analyze (java-kotlin)" (PR #116, #1502): the
//     CodeQL autobuild's mvnw could not fetch the Apache Maven distribution
//     from Maven Central (the URL answers 200; the same job passed before
//     and after). The step's matrix and environment block is left out.
//   - quarkus-21-surefire-failure.log and quarkus-82-failsafe-failure.log:
//     real failures of the candidate on quarkus-super-heroes (jobs
//     144503876815 and 152560790192): failing tests, never re-run.
//
// The #1360 HTTP 429 (quarkus-super-heroes #95/#96/#98, Docker Hub's pull
// rate limit) is quarkus-98-ryuk-429-long.log, matched since v2.
func TestScanRealEvidenceV3(t *testing.T) {
	table := DefaultTable()
	for file, want := range map[string]string{
		"otel-16-maven-central-429.log":         "artifact-transfer",
		"otel-11-maven-central-429.log":         "artifact-transfer",
		"otel-7-docker-build-maven-429.log":     "artifact-transfer",
		"quarkus-116-codeql-autobuild-wget.log": "artifact-transfer",
		"quarkus-98-ryuk-429-long.log":          "registry-rate-limit",
		"quarkus-21-surefire-failure.log":       "",
		"quarkus-82-failsafe-failure.log":       "",
		"compile-error.log":                     "",
		"test-failure.log":                      "",
	} {
		f, err := os.Open("testdata/" + file)
		if err != nil {
			t.Fatal(err)
		}
		got, err := table.Scan(f, MaxLogBytes)
		f.Close()
		if err != nil || got != want {
			t.Errorf("%s: %q %v, want %q", file, got, err, want)
		}
	}
}

// The lines v3 adds, and the hard negatives around each of them.
func TestMatchLineV3(t *testing.T) {
	table := DefaultTable()
	for line, want := range map[string]string{
		// Maven Central's rate limit, as the Maven resolver prints it.
		"[ERROR] \tThe following artifacts could not be resolved: org.apache.maven.plugins:maven-clean-plugin:pom:3.2.0 (absent): Could not transfer artifact org.apache.maven.plugins:maven-clean-plugin:pom:3.2.0 from/to central (https://repo.maven.apache.org/maven2): status code: 429, reason phrase: Too Many Requests (429)": "artifact-transfer",
		"#15 91.88 [ERROR] Non-resolvable import POM: Could not transfer artifact io.quarkus.platform:quarkus-bom:pom:3.32.1 from/to central (https://repo.maven.apache.org/maven2): HTTP Status: 429 @ line 58, column 25":                                                                                                           "artifact-transfer",
		"Could not transfer artifact a:b:pom:1 from/to central (https://repo.maven.apache.org/maven2): 429 Too Many Requests":                                                                                                                                                                                                         "artifact-transfer",
		"Could not GET 'https://repo.maven.apache.org/maven2/a/b/1/b-1.pom'. Received status code 429 from server: Too Many Requests":                                                                                                                                                                                                 "artifact-transfer",
		// The Maven wrapper's distribution download (mvnw, run by the
		// CodeQL autobuild), wget or curl, Maven Central only.
		"[2026-12-19 02:46:49] [build-stdout] [2026-12-19 02:46:49] [autobuild] wget: Failed to fetch https://repo.maven.apache.org/maven2/org/apache/maven/apache-maven/3.10.1/apache-maven-3.10.1-bin.zip": "artifact-transfer",
		"curl: Failed to fetch https://repo1.maven.org/maven2/org/apache/maven/apache-maven/3.9.9/apache-maven-3.9.9-bin.tar.gz":                                                                             "artifact-transfer",
		// Negatives: a status line alone, a test's own 429, a 429 of a
		// loopback or private repository, a missing artifact, a
		// distribution from another host or path, a fetch without the
		// distribution URL.
		"status code: 429, reason phrase: Too Many Requests (429)": "",
		"HTTP Status: 429":                          "",
		"Expected status code <200> but was <429>.": "",
		"Could not transfer artifact a:b:pom:1 from/to local (http://localhost:8081/repository/maven): status code: 429, reason phrase: Too Many Requests (429)": "",
		"Could not transfer artifact a:b:pom:1 from/to nexus (http://10.0.0.7:8081/repository/maven): HTTP Status: 429":                                          "",
		"Could not transfer artifact a:b:pom:1 from/to central (https://repo.maven.apache.org/maven2): status code: 404, reason phrase: Not Found (404)":         "",
		"Could not transfer artifact a:b:pom:1 from/to central (https://repo.maven.apache.org/maven2): status code: 4290":                                        "",
		"Could not GET 'http://localhost:8081/a/b/1/b-1.pom'. Received status code 429 from server: Too Many Requests":                                           "",
		"wget: Failed to fetch https://maven.acme.example/maven2/org/apache/maven/apache-maven/3.10.1/apache-maven-3.10.1-bin.zip":                               "",
		"wget: Failed to fetch https://repo.maven.apache.org/maven2/com/acme/app/1.0/app-1.0.jar":                                                                "",
		"wget: Failed to fetch https://repo.maven.apache.org/maven2/org/apache/maven/apache-maven/3.10.1/apache-maven-3.10.1-bin.zip.sha512":                     "",
		"wget: Failed to fetch": "",
		// Issue #1589 audit: the distribution URL must end the line
		// (trailing whitespace only). wget names a missing or forbidden
		// distribution after the URL; that is no transient failure.
		"wget: Failed to fetch https://repo.maven.apache.org/maven2/org/apache/maven/apache-maven/3.10.1/apache-maven-3.10.1-bin.zip (HTTP 404 Not Found)": "",
		"wget: Failed to fetch https://repo.maven.apache.org/maven2/org/apache/maven/apache-maven/3.10.1/apache-maven-3.10.1-bin.zip (HTTP 403 Forbidden)": "",
		"curl: Failed to fetch https://repo1.maven.org/maven2/org/apache/maven/apache-maven/3.9.9/apache-maven-3.9.9-bin.tar.gz: 404":                      "",
		"wget: Failed to fetch https://repo.maven.apache.org/maven2/org/apache/maven/apache-maven/3.10.1/apache-maven-3.10.1-bin.zip, giving up":           "",
		"wget: Failed to fetch https://repo.maven.apache.org/maven2/org/apache/maven/apache-maven/3.10.1/apache-maven-3.10.1-bin.zip \t\r":                 "artifact-transfer",
		"Failed to fetch apache-maven-3.10.1-bin.zip": "",
	} {
		if got := table.MatchLine(line, true); got != want {
			t.Errorf("%q: %q, want %q", line, got, want)
		}
	}
}

// v2Table is main's table before this change (testdata/signatures-v2.json),
// read under the current version string: the oracle the v3 table is
// compared with.
func v2Table(t *testing.T) Table {
	t.Helper()
	raw, err := os.ReadFile("testdata/signatures-v2.json")
	if err != nil {
		t.Fatal(err)
	}
	table, err := ParseTable([]byte(strings.Replace(string(raw), `"ai-sdlc.check-infra-signatures/v2"`, `"`+TableVersion+`"`, 1)))
	if err != nil {
		t.Fatal(err)
	}
	return table
}

// intendedV3 is the change v3 means to make: a Maven or Gradle transfer of a
// public repository refused with 429, or the Maven wrapper's distribution
// download from Maven Central. Only such lines may change their result.
var intendedV3 = []func(string) bool{
	regexp.MustCompile(`(?i)(could not transfer artifact|could not (get|head) ').*(status code: 429|http status: 429|429 too many requests|received status code 429)`).MatchString,
	mavenDistributionFetch,
}

// mavenDistributionFetch is the oracle of the wrapper download signature,
// written without the table's regular expression: after "wget: failed to
// fetch " or "curl: failed to fetch " comes one Maven Central URL of the
// apache-maven binary distribution, and nothing but whitespace after it.
func mavenDistributionFetch(line string) bool {
	lower := strings.ToLower(line)
	for _, tool := range []string{"wget: failed to fetch ", "curl: failed to fetch "} {
		_, rest, ok := strings.Cut(lower, tool)
		if !ok {
			continue
		}
		url, tail, _ := strings.Cut(rest, " ")
		url = strings.TrimRight(url, " \t\r\n\v\f")
		if strings.TrimSpace(tail) != "" || strings.ContainsAny(url, " \t\r\n") {
			continue
		}
		central := strings.HasPrefix(url, "https://repo.maven.apache.org/maven2/org/apache/maven/apache-maven/") || strings.HasPrefix(url, "https://repo1.maven.org/maven2/org/apache/maven/apache-maven/")
		if central && (strings.HasSuffix(url, "-bin.zip") || strings.HasSuffix(url, "-bin.tar.gz")) {
			return true
		}
	}
	return false
}

// mutations returns the line and generated variants: case flips, doubled
// and tab spacing, quoting, a backslash escape, an indent, and a malformed
// byte, at the start, in the middle and at the end.
func mutations(line string) []string {
	out := []string{line, strings.ToUpper(line), strings.ToLower(line), "    " + line, "\t" + line,
		strings.ReplaceAll(line, " ", "  "), strings.ReplaceAll(line, " ", "\t"),
		`"` + line + `"`, "'" + line + "'", strings.ReplaceAll(line, "/", `\/`),
		"\xff" + line, line + "\xff", strings.ReplaceAll(line, ": ", ":"), strings.ReplaceAll(line, "429", "4 29"),
		line + " ", line + "\r", line + " (HTTP 404 Not Found)", line + " (HTTP 403 Forbidden)", line + ": 404", line + " 503"}
	if n := len(line); n > 2 {
		out = append(out, line[:n/2]+"\xc3"+line[n/2:], line[:n/2]+"~"+line[n/2+1:])
	}
	return out
}

// Against main's table, over every line of every fixture log, the line
// cases of both tables and their generated mutations: v3 adds no false
// reject (no line v2 matched stops matching or matches another signature)
// and no false accept outside the intended change.
func TestV3DifferentialAgainstMain(t *testing.T) {
	v2, v3 := v2Table(t), DefaultTable()
	seeds := []string{
		"Could not transfer artifact a:b:pom:1 from/to central (https://repo): status code: 429, reason phrase: Too Many Requests (429)",
		"Could not transfer artifact a:b:pom:1 from/to central (https://repo): Connection reset",
		"Could not transfer artifact a:b:pom:1 from/to central (https://repo): status code: 502, reason phrase: Bad Gateway (502)",
		"Could not transfer artifact a:b:pom:1 from/to local (http://localhost:8081/repo): status code: 429",
		"Could not GET 'https://repo/a/b/1/b-1.pom'. Received status code 429 from server: Too Many Requests",
		"Could not GET 'https://repo/a/b/1/b-1.pom'. Received status code 404 from server: Not Found",
		"wget: Failed to fetch https://repo.maven.apache.org/maven2/org/apache/maven/apache-maven/3.10.1/apache-maven-3.10.1-bin.zip",
		"wget: Failed to fetch https://example.org/maven2/org/apache/maven/apache-maven/3.10.1/apache-maven-3.10.1-bin.zip",
		"wget: Failed to fetch https://repo.maven.apache.org/maven2/org/apache/maven/apache-maven/3.10.1/apache-maven-3.10.1-bin.zip (HTTP 404 Not Found)",
		"wget: Failed to fetch https://repo.maven.apache.org/maven2/org/apache/maven/apache-maven/3.10.1/apache-maven-3.10.1-bin.zip (HTTP 403 Forbidden)",
		"Expected status code <200> but was <429>.",
		"Error response from daemon: 429 Too Many Requests",
		"HTTP/1.1 429 Too Many Requests",
	}
	entries, err := os.ReadDir("testdata")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".log") {
			continue
		}
		raw, err := os.ReadFile("testdata/" + e.Name())
		if err != nil {
			t.Fatal(err)
		}
		seeds = append(seeds, strings.Split(string(raw), "\n")...)
	}
	lines, same, accepts := 0, 0, 0
	for _, seed := range seeds {
		for _, line := range mutations(seed) {
			for _, killed := range []bool{true, false} {
				lines++
				old, got := v2.MatchLine(line, killed), v3.MatchLine(line, killed)
				if old == got {
					same++
					continue
				}
				intended := false
				for _, match := range intendedV3 {
					intended = intended || match(line)
				}
				if old != "" || got != "artifact-transfer" || !intended {
					t.Errorf("v2 %q, v3 %q (killed=%v): %q", old, got, killed, line)
					continue
				}
				accepts++
			}
		}
	}
	t.Logf("lines=%d unchanged=%d intended-accepts=%d false-rejects=0 unintended-accepts=0", lines, same, accepts)
	if accepts == 0 {
		t.Fatal("the intended change matched nothing")
	}
}
