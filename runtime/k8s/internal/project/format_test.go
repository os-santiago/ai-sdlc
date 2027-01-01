package project

import (
	"strings"
	"testing"
)

func withFormat() Manifest {
	m := generic()
	m.Verification.Format = &Format{Command: []string{"gofmt", "-w", "."}, Paths: []string{"internal/**/*.go"}, TimeoutSeconds: 60}
	return m
}

func TestFormatRoundTripsAndChangesOnlyOptedInDigests(t *testing.T) {
	m := withFormat()
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	parsed, err := ParseManifest(m.Canonical())
	if err != nil || parsed.Digest() != m.Digest() || parsed.Verification.Format == nil || parsed.Verification.Format.TimeoutSeconds != 60 {
		t.Fatal("round trip", err)
	}
	if m.Digest() == generic().Digest() || !strings.Contains(string(m.Canonical()), `"format":{"command":["gofmt","-w","."],"paths":["internal/**/*.go"],"timeoutSeconds":60}`) {
		t.Fatal("format must be bound into the canonical form", string(m.Canonical()))
	}
	if strings.Contains(string(generic().Canonical()), "format") || generic().Verification.FormatSeconds() != 0 {
		t.Fatal("absent format section is encoded or budgeted")
	}
	if got := m.Verification.FormatSeconds(); got != RunOverheadSeconds+120 {
		t.Fatal("format seconds", got)
	}
	for _, bad := range []string{
		strings.Replace(string(m.Canonical()), `"command":["gofmt"`, `"extra":1,"command":["gofmt"`, 1),
		strings.Replace(string(m.Canonical()), `["gofmt","-w","."]`, `"gofmt -w ."`, 1),
		strings.Replace(string(m.Canonical()), `"timeoutSeconds":60}`, `"timeoutSeconds":60,"timeoutSeconds":30}`, 1),
	} {
		if _, err := ParseManifest([]byte(bad)); err == nil {
			t.Fatal("accepted", bad)
		}
	}
}

func TestInvalidFormatSectionsAreRefused(t *testing.T) {
	many := make([]string, MaxFormatPaths+1)
	for i := range many {
		many[i] = "a" + strings.Repeat("b", i) + "/*.go"
	}
	for name, change := range map[string]func(*Format){
		"no command":       func(f *Format) { f.Command = nil },
		"empty argument":   func(f *Format) { f.Command = []string{"gofmt", ""} },
		"hidden rune":      func(f *Format) { f.Command = []string{"gofmt‮"} },
		"short timeout":    func(f *Format) { f.TimeoutSeconds = MinFormatTimeoutSeconds - 1 },
		"long timeout":     func(f *Format) { f.TimeoutSeconds = MaxFormatTimeoutSeconds + 1 },
		"missing timeout":  func(f *Format) { f.TimeoutSeconds = 0 },
		"absolute path":    func(f *Format) { f.Paths = []string{"/etc/*.go"} },
		"dot segment":      func(f *Format) { f.Paths = []string{"../x/*.go"} },
		"character class":  func(f *Format) { f.Paths = []string{"[a-z].go"} },
		"duplicate path":   func(f *Format) { f.Paths = []string{"a/*.go", "a/*.go"} },
		"too many paths":   func(f *Format) { f.Paths = many },
		"outside allow":    func(f *Format) { f.Paths = []string{"docs/**"} },
		"inside deny":      func(f *Format) { f.Paths = []string{"vendor/**/*.go"} },
		"repo automation":  func(f *Format) { f.Paths = []string{".github/**"} },
		"too many command": func(f *Format) { f.Command = make([]string, 33) },
	} {
		m := withFormat()
		change(m.Verification.Format)
		if m.Validate() == nil {
			t.Fatal("accepted", name)
		}
	}
	// Without paths the publication scope alone bounds the formatter.
	m := withFormat()
	m.Verification.Format.Paths = nil
	if err := m.Validate(); err != nil {
		t.Fatal("format without paths refused", err)
	}
}

func TestFormatPathMatching(t *testing.T) {
	f := Format{Command: []string{"x"}, TimeoutSeconds: 10, Paths: []string{"src/main/java/**"}}
	for file, want := range map[string]bool{
		"src/main/java/a/B.java":  true,
		"src/test/java/a/B.java":  false,
		"../src/main/java/B.java": false,
		"":                        false,
	} {
		if f.MatchesFormatPath(file) != want {
			t.Fatal("match", file)
		}
	}
	if !(Format{}).MatchesFormatPath("any/file.go") || (Format{}).MatchesFormatPath("/abs") {
		t.Fatal("no paths matches every clean path only")
	}
}
