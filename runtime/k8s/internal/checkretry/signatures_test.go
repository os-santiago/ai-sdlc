package checkretry

import (
	"os"
	"slices"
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
		"ryuk-429.log":          "registry-rate-limit",
		"auth-resolve.log":      "registry-auth-resolve",
		"runner-lost.log":       "runner-lost",
		"artifact-transfer.log": "artifact-transfer",
		// Candidate defects: a failed assertion mentioning 429, a missing
		// artifact, a compile error.
		"test-failure.log":     "",
		"artifact-missing.log": "",
		"compile-error.log":    "",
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
		"toomanyrequests: You have reached your unauthenticated pull rate limit. https://www.docker.com/increase-rate-limit": "registry-rate-limit",
		"Error response from daemon: 429 Too Many Requests":                                                                  "registry-rate-limit",
		"ERROR: failed to resolve reference \"docker.io/library/postgres:18\": unexpected status: 401 Unauthorized":          "registry-auth-resolve",
		"ERROR: failed to resolve reference \"docker.io/library/postgres:18\": not found":                                    "",
		"failed to authorize: failed to fetch anonymous token":                                                               "",
		"The self-hosted runner: ci-7 lost communication with the server.":                                                   "runner-lost",
		"The runner has received a shutdown signal. This can happen when the runner service is stopped":                      "runner-lost",
		"Could not transfer artifact a:b:pom:1 from/to central (https://repo): Connection reset":                             "artifact-transfer",
		"Could not transfer artifact a:b:pom:1 from/to central (https://repo): status code: 404, reason phrase: Not Found":   "",
		"Could not transfer artifact a:b:pom:1 from/to central (https://repo): Unauthorized":                                 "",
		"Connection reset by peer":                  "",
		"Expected status code <200> but was <429>.": "",
		"": "",
	} {
		if got := table.MatchLine(line); got != want {
			t.Errorf("%q: %q, want %q", line, got, want)
		}
	}
}

// A log is read at most up to the limit, and a line is matched on its first
// MaxLineBytes only.
func TestScanBounds(t *testing.T) {
	table := DefaultTable()
	late := strings.Repeat("x\n", 1000) + "429 Too Many Requests\n"
	if got, _ := table.Scan(strings.NewReader(late), 1000); got != "" {
		t.Fatal("read past the limit")
	}
	if got, _ := table.Scan(strings.NewReader(late), int64(len(late))); got != "registry-rate-limit" {
		t.Fatal("missed within the limit")
	}
	long := strings.Repeat("a", MaxLineBytes) + " 429 Too Many Requests\nok\n"
	if got, _ := table.Scan(strings.NewReader(long), MaxLogBytes); got != "" {
		t.Fatal("matched beyond the line bound")
	}
	split := strings.Repeat("a", MaxLineBytes-30) + " 429 Too Many Requests\n"
	if got, _ := table.Scan(strings.NewReader(split), MaxLogBytes); got != "registry-rate-limit" {
		t.Fatal("missed a line split by the reader")
	}
	if got, _ := table.Scan(strings.NewReader("no newline toomanyrequests"), MaxLogBytes); got != "registry-rate-limit" {
		t.Fatal("missed the last line")
	}
}

// Invalid tables are refused.
func TestParseTableRefusesInvalid(t *testing.T) {
	valid := `{"version":"` + TableVersion + `","description":"d","signatures":[{"id":"a","description":"d","anyOf":[{"allOf":["x"]}]}]}`
	if _, err := ParseTable([]byte(valid)); err != nil {
		t.Fatal(err)
	}
	for name, raw := range map[string]string{
		"version":   strings.Replace(valid, TableVersion, "v0", 1),
		"no-sigs":   `{"version":"` + TableVersion + `","description":"d","signatures":[]}`,
		"bad-id":    strings.Replace(valid, `"id":"a"`, `"id":"A b"`, 1),
		"duplicate": strings.Replace(valid, `}]}`, `},{"id":"a","description":"d","anyOf":[{"allOf":["y"]}]}]}`, 1),
		"regex":     strings.Replace(valid, `["x"]`, `["("]`, 1),
		"empty":     strings.Replace(valid, `["x"]`, `["x*"]`, 1),
		"no-alt":    strings.Replace(valid, `[{"allOf":["x"]}]`, `[]`, 1),
		"unknown":   strings.Replace(valid, `"description":"d",`, `"description":"d","extra":1,`, 1),
		"no-desc":   strings.Replace(valid, `"id":"a","description":"d"`, `"id":"a","description":" "`, 1),
	} {
		if _, err := ParseTable([]byte(raw)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}
