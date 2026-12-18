package checkretry

import (
	"errors"
	"io"
	"os"
	"regexp"
	"regexp/syntax"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The shipped table is valid, versioned and names exactly the reviewed
// signatures, in order. Changing the table changes this test.
func TestDefaultTableIsVersionedData(t *testing.T) {
	table := DefaultTable()
	if table.Version != TableVersion {
		t.Fatal(table.Version)
	}
	if got, want := table.IDs(), []string{"registry-rate-limit", "registry-auth-resolve", "runner-lost", "artifact-transfer"}; !slices.Equal(got, want) {
		t.Fatalf("signatures %v, want %v", got, want)
	}
}

// Each fixture log is classified by the shipped table: infrastructure
// signatures, and failures of the candidate that keep today's refusal.
func TestScanFixtureLogs(t *testing.T) {
	table := DefaultTable()
	for file, want := range map[string]string{
		"ryuk-429.log": "registry-rate-limit",
		// The motivating case, quarkus-super-heroes#98: the real job
		// log's failed step (Testcontainers' Ryuk pull refused with 429 by
		// auth.docker.io), with the Surefire stack traces of more failing
		// @QuarkusTest classes, 3439 lines between the last 429 and the
		// step's ##[error].
		"quarkus-98-ryuk-429-long.log": "registry-rate-limit",
		"docker-pull-429.log":          "registry-rate-limit",
		"auth-resolve.log":             "registry-auth-resolve",
		"runner-lost.log":              "runner-lost",
		"artifact-transfer.log":        "artifact-transfer",
		"gradle-503.log":               "artifact-transfer",
		// Candidate defects: a failed assertion mentioning 429, a missing
		// artifact, a compile error.
		"test-failure.log":     "",
		"artifact-missing.log": "",
		"compile-error.log":    "",
		// Hard negatives (the candidate's own output in the job log): a
		// RestAssured trace of the application's 429, an application
		// rate limiter's 429 and toomanyrequests in test output, a
		// misspelled, private or missing image (401, 403, 404), and a
		// missing or refused artifact (404, 401).
		"restassured-429.log":    "",
		"app-429.log":            "",
		"ghcr-typo.log":          "",
		"artifact-not-found.log": "",
		// The re-audit's examples: a pom repository and a compose registry
		// on localhost, a test printing the daemon's toomanyrequests and
		// the runner's shutdown message before it fails, and Testcontainers
		// recovering from a Docker Hub rate limit in an earlier step (the
		// same-step case is below).
		"pom-localhost.log":              "",
		"compose-localhost-registry.log": "",
		"printed-infra-messages.log":     "",
		"recovered-earlier-step.log":     "",
		// A pull that recovered in the same step as a later real test
		// failure still matches (one re-run, then the re-run's own
		// failure is refused as required-check-failed): the section is
		// not cut by lines, so the motivating long Quarkus log matches.
		"testcontainers-recovered.log": "registry-rate-limit",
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

// Every alternative needs all of its patterns on one line.
func TestMatchLineSignatures(t *testing.T) {
	table := DefaultTable()
	for line, want := range map[string]string{
		"toomanyrequests: You have reached your unauthenticated pull rate limit. https://www.docker.com/increase-rate-limit":                "registry-rate-limit",
		"Error response from daemon: 429 Too Many Requests":                                                                                 "registry-rate-limit",
		"unexpected status code https://registry-1.docker.io/v2/library/postgres/manifests/17: 429 Too Many Requests":                       "registry-rate-limit",
		"failed to copy: httpReadSeeker: failed open: unexpected status code https://ghcr.io/v2/a/b/blobs/sha256:00: 429 Too Many Requests": "registry-rate-limit",
		"HTTP/1.1 429 Too Many Requests":                                          "",
		"GET http://localhost:8080/api/v2/items/1 answered 429 Too Many Requests": "",
		"{\"error\":\"toomanyrequests\",\"detail\":\"rate limit exceeded\"}":      "",
		"ERROR: failed to resolve reference \"docker.io/library/postgres:18\": failed to authorize: failed to fetch anonymous token: unexpected status: 503 Service Unavailable":                    "registry-auth-resolve",
		"ERROR: failed to resolve reference \"docker.io/library/postgres:18\": failed to do request: Head \"https://registry-1.docker.io/v2/library/postgres/manifests/18\": dial tcp: i/o timeout": "registry-auth-resolve",
		"ERROR: failed to resolve reference \"docker.io/library/postgres:18\": unexpected status: 401 Unauthorized":                                                                                 "",
		"ERROR: failed to resolve reference \"ghcr.io/acme/typo:1\": failed to authorize: failed to fetch anonymous token: unexpected status: 404 Not Found":                                        "",
		"ERROR: failed to resolve reference \"docker.io/library/postgres:18\": not found":                                                                                                           "",
		"failed to authorize: failed to fetch anonymous token: unexpected status: 503 Service Unavailable":                                                                                          "",
		"##[error]The self-hosted runner: ci-7 lost communication with the server.":                                                                                                                 "runner-lost",
		"##[error]The runner has received a shutdown signal. This can happen when the runner service is stopped":                                                                                    "runner-lost",
		"The runner has received a shutdown signal.":                                                                               "",
		"Could not transfer artifact a:b:pom:1 from/to central (https://repo): Connection reset":                                   "artifact-transfer",
		"Could not transfer artifact a:b:pom:1 from/to central (https://repo): status code: 502, reason phrase: Bad Gateway (502)": "artifact-transfer",
		"Could not GET 'https://repo/a/b/1/b-1.pom'. Received status code 502 from server: Bad Gateway":                            "artifact-transfer",
		"Could not transfer artifact a:b:pom:1 from/to central (https://repo): status code: 404, reason phrase: Not Found":         "",
		"Could not transfer artifact a:b:pom:1 from/to central (https://repo): Unauthorized":                                       "",
		"Could not GET 'https://repo/a/b/1/b-1.pom'. Received status code 404 from server: Not Found":                              "",
		"Could not transfer artifact: Connection reset":                                                                            "",
		"Connection reset by peer":                  "",
		"Expected status code <200> but was <429>.": "",
		"": "",
	} {
		if got := table.MatchLine(line, true); got != want {
			t.Errorf("%q: %q, want %q", line, got, want)
		}
	}
}

// ts is the runner's line prefix the section markers are anchored to.
const ts = "2026-12-16T18:00:00.0000000Z "

// A log is read at most up to the limit, and a line is matched on its first
// MaxLineBytes only. A log without an error annotation never matches.
func TestScanBounds(t *testing.T) {
	table := DefaultTable()
	const fail = ts + "##[error]Process completed with exit code 1.\n"
	const hit = "Error response from daemon: 429 Too Many Requests\n"
	late := strings.Repeat("x\n", 300) + hit + fail
	if got, _ := table.Scan(strings.NewReader(late), 600); got != "" {
		t.Fatal("read past the limit")
	}
	if got, _ := table.Scan(strings.NewReader(late), int64(len(late))); got != "registry-rate-limit" {
		t.Fatal("missed within the limit")
	}
	if got, _ := table.Scan(strings.NewReader(hit), MaxLogBytes); got != "" {
		t.Fatal("matched a log without a failure")
	}
	long := strings.Repeat("a", MaxLineBytes) + " " + hit + "ok\n" + fail
	if got, _ := table.Scan(strings.NewReader(long), MaxLogBytes); got != "" {
		t.Fatal("matched beyond the line bound")
	}
	split := strings.Repeat("a", MaxLineBytes-60) + " " + hit + fail
	if got, _ := table.Scan(strings.NewReader(split), MaxLogBytes); got != "registry-rate-limit" {
		t.Fatal("missed a line split by the reader")
	}
	if got, _ := table.Scan(strings.NewReader(ts+"##[error]toomanyrequests: pull rate limit"), MaxLogBytes); got != "registry-rate-limit" {
		t.Fatal("missed the marker line without a newline")
	}
	// A marker without the runner's prefix is step output, not a marker:
	// no error annotation, no match.
	if got, _ := table.Scan(strings.NewReader("##[error]toomanyrequests: pull rate limit"), MaxLogBytes); got != "" {
		t.Fatal("matched an unanchored marker")
	}
}

// Only the failed step's section counts: an earlier step's lines and lines
// after the failure are never matched.
func TestScanFailedStepSection(t *testing.T) {
	table := DefaultTable()
	const fail = ts + "##[error]Process completed with exit code 1.\n"
	const hit = "Error response from daemon: 429 Too Many Requests\n"
	earlier := ts + "##[group]Run docker pull postgres:17\n" + hit + "17: Pulling from library/postgres\n" + ts + "##[group]Run ./mvnw verify\n[ERROR] Tests run: 3, Failures: 1\n" + fail
	if got, _ := table.Scan(strings.NewReader(earlier), MaxLogBytes); got != "" {
		t.Fatal("matched an earlier step")
	}
	// The whole section counts, however long: thousands of stack trace
	// lines may follow the pull that failed.
	far := ts + "##[group]Run ./mvnw verify\n" + hit + strings.Repeat("\tat io.quarkus.test.junit.QuarkusTestExtension.throwBootFailureException(QuarkusTestExtension.java:670)\n", 20000) + fail
	if got, _ := table.Scan(strings.NewReader(far), MaxLogBytes); got != "registry-rate-limit" {
		t.Fatal("missed early in a long section")
	}
	after := ts + "##[group]Run ./mvnw verify\n" + fail + ts + "##[group]Run post\n" + hit
	if got, _ := table.Scan(strings.NewReader(after), MaxLogBytes); got != "" {
		t.Fatal("matched after the failure")
	}
	// A runner message counts only when the step never reported its exit.
	lost := ts + "##[group]Run ./mvnw verify\n" + ts + "##[error]The runner has received a shutdown signal.\n" + ts + "##[error]The operation was canceled.\n"
	if got, _ := table.Scan(strings.NewReader(lost), MaxLogBytes); got != "runner-lost" {
		t.Fatal("missed a killed step")
	}
	if got, _ := table.Scan(strings.NewReader(lost+fail), MaxLogBytes); got != "" {
		t.Fatal("matched a runner message of a step that exited")
	}
}

func TestSubNeedsWithoutRequiredLiteral(t *testing.T) {
	// Parse without Simplify so the zero-minimum repeat reaches OpRepeat.
	for _, pattern := range []string{"abc|[0-9]", "(abc){0,2}"} {
		re, err := syntax.Parse(pattern, syntax.Perl)
		if err != nil {
			t.Fatal(err)
		}
		if got := subNeeds(re); len(got) != 0 {
			t.Errorf("%q requires no literal, got %v", pattern, got)
		}
	}
}

// Mid-line quotes are ignored. Step output that starts with a marker
// receives the same timestamp as a runner annotation and counts as one.
func TestScanAnchoredMarkers(t *testing.T) {
	table := DefaultTable()
	const fail = ts + "##[error]Process completed with exit code 1.\n"
	const hit = ts + "Error response from daemon: 429 Too Many Requests\n"
	// A mid-line "##[group]Run ..." does not reset the section.
	printedGroup := ts + "##[group]Run ./mvnw verify\n" + hit + ts + `echo "##[group]Run ./cleanup"` + "\n" + fail
	if got, _ := table.Scan(strings.NewReader(printedGroup), MaxLogBytes); got != "registry-rate-limit" {
		t.Fatal("a printed group marker reset the section")
	}
	printedCommand := hit + ts + "test log: ::group::Run ./cleanup\n" + fail
	if got, err := table.Scan(strings.NewReader(printedCommand), MaxLogBytes); err != nil || got != "registry-rate-limit" {
		t.Fatalf("quoted group command: got %q, %v", got, err)
	}
	// A step printing a group at the start of a line resets the section.
	printedStart := hit + ts + "##[group]Run ./cleanup\n" + fail
	if got, err := table.Scan(strings.NewReader(printedStart), MaxLogBytes); err != nil || got != "" {
		t.Fatalf("line-leading group: got %q, %v", got, err)
	}
	printedFailure := hit + ts + "##[error]example from test output\n"
	if got, err := table.Scan(strings.NewReader(printedFailure), MaxLogBytes); err != nil || got != "registry-rate-limit" {
		t.Fatalf("line-leading error: got %q, %v", got, err)
	}
	// A step quoting "##[error]" does not end the section early.
	printedErr := ts + "##[group]Run ./mvnw verify\n" + ts + `test log: expected "##[error]" here` + "\n" + hit + fail
	if got, _ := table.Scan(strings.NewReader(printedErr), MaxLogBytes); got != "registry-rate-limit" {
		t.Fatal("a printed error marker ended the section early")
	}
	// ...and is no failure by itself.
	onlyPrinted := ts + "##[group]Run ./mvnw verify\n" + hit + ts + `test log: expected "##[error]" here` + "\n"
	if got, _ := table.Scan(strings.NewReader(onlyPrinted), MaxLogBytes); got != "" {
		t.Fatal("a printed error marker was taken for the failure")
	}
	// A step quoting the process-exit report does not report the exit: a
	// killed step is still one.
	printedExit := ts + "##[group]Run ./mvnw verify\n" + ts + `oops: ##[error]Process completed with exit code 1` + "\n" + ts + "##[error]The runner has received a shutdown signal.\n"
	if got, _ := table.Scan(strings.NewReader(printedExit), MaxLogBytes); got != "runner-lost" {
		t.Fatal("a printed process-exit report counted as the step's exit")
	}
	// The real report still does.
	realExit := ts + "##[group]Run ./mvnw verify\n" + ts + "##[error]The runner has received a shutdown signal.\n" + fail
	if got, _ := table.Scan(strings.NewReader(realExit), MaxLogBytes); got != "" {
		t.Fatal("an anchored process-exit report did not count")
	}
}

// The prefilter is exact: a line a signature's patterns can match is never
// ruled out, checked over every line of every fixture log and of the
// matched-line cases. And it does rule lines out, which is the point of it.
func TestPrefilterExact(t *testing.T) {
	table := DefaultTable()
	lines := []string{
		"toomanyrequests: You have reached your unauthenticated pull rate limit. https://www.docker.com/increase-rate-limit",
		"Error response from daemon: 429 Too Many Requests",
		"ERROR: failed to resolve reference \"docker.io/library/postgres:18\": failed to authorize: failed to fetch anonymous token: unexpected status: 503 Service Unavailable",
		"##[error]The self-hosted runner: ci-7 lost communication with the server.",
		"Could not GET 'https://repo/a/b/1/b-1.pom'. Received status code 502 from server: Bad Gateway",
		"HTTP/1.1 429 Too Many Requests",
		"",
	}
	// Mutate one byte at a time in each ASCII example. Some edits break a
	// required literal, while others preserve a match in a variable field.
	for _, seed := range lines {
		for i := range seed {
			lines = append(lines, seed[:i]+"~"+seed[i+1:])
		}
	}
	entries, err := os.ReadDir("testdata")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		raw, err := os.ReadFile("testdata/" + e.Name())
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, strings.Split(string(raw), "\n")...)
	}
	for _, line := range lines {
		l := lineText{raw: line}
		for _, s := range table.Signatures {
			matches := false
			for _, a := range s.alternatives {
				if matchAll(a.all, line) && !matchAny(a.none, line) {
					matches = true
					break
				}
			}
			if matches && !s.filter.maybe(&l) {
				t.Fatalf("%s ruled out a line it matches: %q", s.ID, line)
			}
		}
	}
	// A line none of the signatures' literals appear in is ruled out: its
	// patterns are never run.
	l := lineText{raw: ts + "[INFO] Compiling 3 source files"}
	for _, s := range table.Signatures {
		if s.filter.maybe(&l) {
			t.Fatalf("%s passed a line it cannot match", s.ID)
		}
	}
}

// A signature whose patterns yield no literal is never ruled out, and the
// fold-min form follows RE2's simple folding: a non-ASCII rune of the orbit
// (long s) still passes a case-insensitive literal.
func TestPrefilterBoundaries(t *testing.T) {
	open, err := ParseTable([]byte(`{"version":"` + TableVersion + `","description":"d","signatures":[{"id":"a","description":"d","anyOf":[{"allOf":["[a-z]+"]}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if !open.Signatures[0].filter.maybe(&lineText{raw: "0123"}) {
		t.Fatal("ruled out a signature with no literal requirement")
	}
	folded, err := ParseTable([]byte(`{"version":"` + TableVersion + `","description":"d","signatures":[{"id":"a","description":"d","anyOf":[{"allOf":["(?i)sock"]}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"ſocket", "SOCKET", "a sock"} {
		if got := folded.MatchLine(line, true); got != "a" {
			t.Fatalf("%q: %q, want a", line, got)
		}
	}
	// The filter still rules lines out: no pattern run, no match.
	if got := folded.MatchLine("0123", true); got != "" {
		t.Fatalf("matched a line without the literal: %q", got)
	}
}

// Scan stops reading once the result cannot change: a read error past a
// completed section is never reached; one past a killed-step match (still
// waiting on the process-exit check) is returned.
type failReader struct{ err error }

func (f failReader) Read([]byte) (int, error) { return 0, f.err }

func TestScanStopsWhenDecided(t *testing.T) {
	table := DefaultTable()
	const fail = ts + "##[error]Process completed with exit code 1.\n"
	const hit = "Error response from daemon: 429 Too Many Requests\n"
	boom := failReader{errors.New("boom")}
	// The section completed and no killedStep signature matched: the rest
	// of the log is never read.
	decided := ts + "##[group]Run ./mvnw verify\n" + hit + fail
	got, err := table.Scan(io.MultiReader(strings.NewReader(decided), boom), MaxLogBytes)
	if err != nil || got != "registry-rate-limit" {
		t.Fatalf("%q %v, want registry-rate-limit", got, err)
	}
	// A matched killedStep signature still waits on the process-exit
	// check: the read error is returned.
	killed := ts + "##[group]Run ./mvnw verify\n" + ts + "##[error]The runner has received a shutdown signal.\n"
	if got, err := table.Scan(io.MultiReader(strings.NewReader(killed), boom), MaxLogBytes); err == nil || got != "" {
		t.Fatalf("%q %v, want a read error", got, err)
	}
	// A section that never failed fails closed on a read error.
	open := ts + "##[group]Run ./mvnw verify\n" + hit
	if got, err := table.Scan(io.MultiReader(strings.NewReader(open), boom), MaxLogBytes); err == nil || got != "" {
		t.Fatalf("%q %v, want a read error", got, err)
	}
}

// Invalid tables are refused.
func TestParseTableRefusesInvalid(t *testing.T) {
	valid := `{"version":"` + TableVersion + `","description":"d","signatures":[{"id":"a","description":"d","anyOf":[{"allOf":["x"]}]}]}`
	if _, err := ParseTable([]byte(valid)); err != nil {
		t.Fatal(err)
	}
	for name, raw := range map[string]string{
		"version":    strings.Replace(valid, TableVersion, "v0", 1),
		"no-sigs":    `{"version":"` + TableVersion + `","description":"d","signatures":[]}`,
		"bad-id":     strings.Replace(valid, `"id":"a"`, `"id":"A b"`, 1),
		"duplicate":  strings.Replace(valid, `}]}`, `},{"id":"a","description":"d","anyOf":[{"allOf":["y"]}]}]}`, 1),
		"regex":      strings.Replace(valid, `["x"]`, `["("]`, 1),
		"empty":      strings.Replace(valid, `["x"]`, `["x*"]`, 1),
		"no-alt":     strings.Replace(valid, `[{"allOf":["x"]}]`, `[]`, 1),
		"unknown":    strings.Replace(valid, `"description":"d",`, `"description":"d","extra":1,`, 1),
		"no-desc":    strings.Replace(valid, `"id":"a","description":"d"`, `"id":"a","description":" "`, 1),
		"none-bad":   strings.Replace(valid, `["x"]}`, `["x"],"noneOf":["("]}`, 1),
		"none-empty": strings.Replace(valid, `["x"]}`, `["x"],"noneOf":[".*"]}`, 1),
	} {
		if _, err := ParseTable([]byte(raw)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

// The scan's cost on a no-match section is the read plus the prefilter, not
// every signature's patterns per line.
func BenchmarkScanNoMatch(b *testing.B) {
	table := DefaultTable()
	var sb strings.Builder
	for sb.Len() < MaxLogBytes {
		sb.WriteString(ts + "[INFO]   Downloaded from central: https://repo.maven.apache.org/maven2/a/b/1/b-1.jar (12 kB at 234 kB/s)\n")
	}
	log := sb.String()
	b.SetBytes(MaxLogBytes)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if got, err := table.Scan(strings.NewReader(log), MaxLogBytes); err != nil || got != "" {
			b.Fatal(got, err)
		}
	}
}

// A section that matched still pays the read to its error marker, and the
// rest of the log is never touched when no killedStep signature matched.
func BenchmarkScanMatch(b *testing.B) {
	table := DefaultTable()
	var sb strings.Builder
	sb.WriteString(ts + "##[group]Run ./mvnw verify\nError response from daemon: 429 Too Many Requests\n")
	for sb.Len() < MaxLogBytes-256 {
		sb.WriteString(ts + "\tat io.quarkus.test.junit.QuarkusTestExtension.throwBootFailureException(QuarkusTestExtension.java:670)\n")
	}
	sb.WriteString(ts + "##[error]Process completed with exit code 1.\n")
	log := sb.String()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if got, err := table.Scan(strings.NewReader(log), MaxLogBytes); err != nil || got != "registry-rate-limit" {
			b.Fatal(got, err)
		}
	}
}

func TestMatchLineMalformedUTF8(t *testing.T) {
	for _, pattern := range []string{`^.\x{FFFD}$`, `(?i)^a\x{FFFD}$`} {
		table, err := ParseTable([]byte(`{"version":"` + TableVersion + `","description":"d","signatures":[{"id":"a","description":"d","anyOf":[{"allOf":[` + strconv.Quote(pattern) + `]}]}]}`))
		if err != nil {
			t.Fatal(err)
		}
		re := regexp.MustCompile(pattern)
		for _, line := range []string{"a\xff", "A\x80", "a\uFFFD", "a\xff\xff", "ab"} {
			if got, want := table.MatchLine(line, true) == "a", re.MatchString(line); got != want {
				t.Errorf("%q on %q: MatchLine matched %t, regexp matched %t", pattern, line, got, want)
			}
		}
		if n, ok := needs(pattern); !ok || len(n) != 0 {
			t.Errorf("%q: expected no required literal, got %v", pattern, n)
		}
	}
}
