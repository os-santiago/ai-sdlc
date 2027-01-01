package failuresummary

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
)

// A compiler message keeps single-spaced printable ASCII of the allowlist,
// is cut at MaxMessage bytes, and is dropped with any other byte.
func TestCleanMessageBoundsCharsetAndLength(t *testing.T) {
	for _, c := range []struct {
		raw, want string
		cut       bool
	}{
		{"", "", false},
		{"   \t ", "", false},
		{" cannot find symbol", "cannot find symbol", false},
		{"incompatible\ttypes:  String  cannot be converted to int", "incompatible types: String cannot be converted to int", false},
		{"TS2322: Type 'string' is not assignable to type 'number'.", "TS2322: Type 'string' is not assignable to type 'number'.", false},
		{`"strings" imported and not used`, `"strings" imported and not used`, false},
		{"incompatible types: List<String> cannot be converted to int[]", "incompatible types: List<String> cannot be converted to int[]", false},
		{"a`b", "", true},
		{`a\b`, "", true},
		{"a&b", "", true},
		{"café not found", "", true},
		{"a\x1bb", "", true},
		{"a\x00b", "", true},
		{strings.Repeat("a", MaxMessage), strings.Repeat("a", MaxMessage), false},
		{strings.Repeat("a", MaxMessage+1), strings.Repeat("a", MaxMessage), true},
		// A cut never leaves a trailing space.
		{strings.Repeat("a", MaxMessage-1) + " bcd", strings.Repeat("a", MaxMessage-1), true},
		// A cut inside a multi-byte rune is refused by the charset.
		{strings.Repeat("a", MaxMessage-1) + "é", "", true},
	} {
		got, cut := CleanMessage(c.raw)
		if got != c.want || cut != c.cut {
			t.Fatalf("CleanMessage(%q) = %q, %t; want %q, %t", c.raw, got, cut, c.want, c.cut)
		}
		if got != "" && !ValidMessage(got) {
			t.Fatalf("CleanMessage kept an invalid message %q", got)
		}
	}
	for _, bad := range []string{"", " a", "a ", "a  b", "a\nb", "a\tb", strings.Repeat("a", MaxMessage+1)} {
		if ValidMessage(bad) {
			t.Fatalf("ValidMessage(%q)", bad)
		}
	}
}

func worstCase(message string) Summary {
	s := Summary{FailingTests: []string{}, CompilerErrors: []Location{}, MissingDependencies: true, Truncated: true}
	for i := 0; i < MaxFailingTests; i++ {
		s.FailingTests = append(s.FailingTests, fmt.Sprintf("%d%s", i, strings.Repeat("x", MaxName-1)))
	}
	for i := 0; i < MaxCompilerErrors; i++ {
		s.CompilerErrors = append(s.CompilerErrors, Location{Path: fmt.Sprintf("%d%s", i, strings.Repeat("y", MaxName-1)), Line: MaxSourceLine, Column: MaxSourceColumn, Message: message})
	}
	return s
}

// Without messages, a summary at every other bound fits MaxEncodedBytes, so
// Fit always reaches the bound by dropping messages; it drops them last
// first and marks the summary.
func TestFitKeepsTheEncodedSizeWithinTheBound(t *testing.T) {
	bare := worstCase("")
	if raw, _ := json.Marshal(bare); len(raw) > MaxEncodedBytes || !Valid(bare) {
		t.Fatalf("a summary without messages is %d bytes, bound %d", len(raw), MaxEncodedBytes)
	}
	// '<' and '>' take six bytes each in encoding/json form.
	full := worstCase(strings.Repeat("<>", MaxMessage/2))
	if Valid(full) {
		t.Fatal("an oversized summary was valid")
	}
	if worst := Fit(full); !Valid(worst) || !worst.Truncated {
		t.Fatal("the worst case does not fit")
	}
	full.FailingTests = []string{}
	fitted := Fit(full)
	raw, _ := json.Marshal(fitted)
	if len(raw) > MaxEncodedBytes || !Valid(fitted) || !fitted.Truncated {
		t.Fatalf("fitted summary is %d bytes", len(raw))
	}
	if fitted.CompilerErrors[0].Message == "" || fitted.CompilerErrors[MaxCompilerErrors-1].Message != "" {
		t.Fatalf("messages not dropped last first: %+v", fitted.CompilerErrors)
	}
	if full.CompilerErrors[MaxCompilerErrors-1].Message == "" {
		t.Fatal("Fit changed the caller's slice")
	}
	for i := range fitted.CompilerErrors {
		if Position(fitted.CompilerErrors[i]) != Position(full.CompilerErrors[i]) {
			t.Fatal("Fit changed a location")
		}
	}
	small := Summary{FailingTests: []string{}, CompilerErrors: []Location{{Path: "A.java", Line: 1, Message: "x"}}}
	if got := Fit(small); got.Truncated || got.CompilerErrors[0].Message != "x" {
		t.Fatal("Fit changed a summary within the bound", got)
	}
}

// Valid refuses a message outside the charset or length, a credential-shaped
// message, and two entries at one position whatever their messages.
func TestValidRefusesUnsafeMessages(t *testing.T) {
	good := Summary{FailingTests: []string{}, CompilerErrors: []Location{{Path: "a/B.java", Line: 1, Column: 2, Message: "cannot find symbol"}}}
	if !Valid(good) {
		t.Fatal("valid summary refused")
	}
	for _, message := range []string{" x", "a\nb", "a`b", strings.Repeat("a", MaxMessage+1), "token ghp_" + strings.Repeat("A1b2", 9)} {
		s := good
		s.CompilerErrors = []Location{{Path: "a/B.java", Line: 1, Column: 2, Message: message}}
		if Valid(s) {
			t.Fatalf("accepted message %q", message)
		}
	}
	twice := good
	twice.CompilerErrors = append(append([]Location{}, good.CompilerErrors...), Location{Path: "a/B.java", Line: 1, Column: 2, Message: "other"})
	if Valid(twice) {
		t.Fatal("accepted two entries at one position")
	}
}

// A summary recorded before messages existed (no "message" key) still
// decodes strictly, validates, and re-encodes byte for byte, which is what
// the store's canonical check of a repair summary compares.
func TestSummariesWithoutMessagesKeepTheirEncoding(t *testing.T) {
	stored := []byte(`{"failingTests":["io.quarkus.sample.VillainResourceTest.shouldGetRandomVillain"],"compilerErrors":[{"path":"rest-villains/src/main/java/io/V.java","line":12,"column":5}],"missingDependencies":false,"truncated":false}`)
	var s Summary
	if err := authority.DecodeStrict(stored, &s); err != nil || !Valid(s) || HasMessages(s) {
		t.Fatal("stored summary refused", err)
	}
	if again, _ := json.Marshal(s); !bytes.Equal(again, stored) {
		t.Fatalf("re-encoded differently:\n%s", again)
	}
	s.CompilerErrors[0].Message = "cannot find symbol"
	raw, _ := json.Marshal(s)
	if !bytes.Contains(raw, []byte(`"column":5,"message":"cannot find symbol"}`)) {
		t.Fatalf("message encoding: %s", raw)
	}
}

// Test failure messages (issue 1019): cleaned and bounded, one per failing
// test in FailingTests order, dropped by Fit before compiler messages.
func TestTestFailureMessages(t *testing.T) {
	if kept, cut := CleanTestMessage("  a\t b  \n\néc\\d`\n1\n2\n3\n4\n5\n6"); kept != "a b\nc?d?\n1\n2\n3\n4" || !cut {
		t.Fatalf("clean %q %v", kept, cut)
	}
	if kept, cut := CleanTestMessage(strings.Repeat("x", MaxTestMessage) + "\nmore"); kept != strings.Repeat("x", MaxTestMessage) || !cut {
		t.Fatal("byte bound", len(kept), cut)
	}
	if kept, cut := CleanTestMessage("expected: 3\n but was: 2"); kept != "expected: 3\nbut was: 2" || cut {
		t.Fatalf("plain %q %v", kept, cut)
	}
	s := Summary{FailingTests: []string{"a.B.x", "a.B.y", "a.B.z"}, CompilerErrors: []Location{{Path: "A.java", Line: 1, Message: "cannot find symbol"}},
		FailureMessages: []TestFailure{{Test: "a.B.x", Type: "java.lang.AssertionError", Message: "expected 1"}, {Test: "a.B.z", Message: "boom"}}}
	if !Valid(s) || !HasTestMessages(s) || IsEmpty(Summary{FailingTests: []string{}, CompilerErrors: []Location{}, FailureMessages: s.FailureMessages}) {
		t.Fatal("valid summary refused")
	}
	for name, messages := range map[string][]TestFailure{
		"not failing":  {{Test: "a.B.w", Message: "x"}},
		"out of order": {{Test: "a.B.z", Message: "x"}, {Test: "a.B.x", Message: "y"}},
		"duplicate":    {{Test: "a.B.x", Message: "x"}, {Test: "a.B.x", Message: "y"}},
		"empty":        {{Test: "a.B.x", Message: ""}},
		"bad type":     {{Test: "a.B.x", Type: "a b", Message: "x"}},
		"control":      {{Test: "a.B.x", Message: "a\x1bb"}},
		"space":        {{Test: "a.B.x", Message: "a \nb"}},
		"secret":       {{Test: "a.B.x", Message: "token ghp_" + strings.Repeat("A1b2", 9)}},
	} {
		bad := s
		bad.FailureMessages = messages
		if Valid(bad) {
			t.Fatal("accepted", name)
		}
	}
	// Fit drops test messages, last first, before any compiler message.
	big := s
	big.FailureMessages = []TestFailure{{Test: "a.B.x", Message: strings.Repeat("<", MaxTestMessage)}, {Test: "a.B.y", Message: strings.Repeat("<", MaxTestMessage)},
		{Test: "a.B.z", Message: strings.Repeat("<", MaxTestMessage)}}
	fitted := Fit(big)
	if len(fitted.FailureMessages) != 0 || !fitted.Truncated || fitted.CompilerErrors[0].Message == "" || !Valid(fitted) || len(big.FailureMessages) != 3 {
		t.Fatalf("fit %+v", fitted)
	}
	big.FailureMessages = big.FailureMessages[:1]
	big.FailureMessages[0].Message = strings.Repeat("x", MaxTestMessage)
	if fitted := Fit(big); len(fitted.FailureMessages) != 1 || fitted.Truncated {
		t.Fatalf("a summary within the bound changed: %+v", fitted)
	}
}

// An analysis summary (issue #1872) lists failed analysis commands and
// nothing else, in a closed shape; every other summary keeps its bytes.
func TestAnalysisSummaryShape(t *testing.T) {
	analysis := func(failures ...AnalysisFailure) Summary {
		s := Empty()
		s.AnalysisFailures = failures
		return s
	}
	f401 := AnalysisFinding{Path: "src/words.py", Line: 1, Column: 8, Code: "F401"}
	ok := analysis(AnalysisFailure{Command: 0, ExitCode: 1, Findings: []AnalysisFinding{f401, {Path: "src/words.py"}}},
		AnalysisFailure{Command: 2, ExitCode: 124, Findings: []AnalysisFinding{}})
	if !Valid(ok) || !HasAnalysis(ok) || IsEmpty(ok) {
		t.Fatal("valid analysis summary refused")
	}
	if raw, _ := json.Marshal(ok); !strings.Contains(string(raw), `"analysisFailures":[{"command":0,"exitCode":1,"findings":[{"path":"src/words.py","line":1,"column":8,"code":"F401"},{"path":"src/words.py","line":0,"column":0}]}`) {
		t.Fatal(string(raw))
	}
	if raw, _ := json.Marshal(Empty()); string(raw) != `{"failingTests":[],"compilerErrors":[],"missingDependencies":false,"truncated":false}` {
		t.Fatal("the empty summary changed its bytes", string(raw))
	}
	withTests := ok
	withTests.FailingTests = []string{"a.b"}
	withCompiler := ok
	withCompiler.CompilerErrors = []Location{{Path: "a.go", Line: 1}}
	withMissing := ok
	withMissing.MissingDependencies = true
	many := []AnalysisFinding{}
	for i := 0; i <= MaxAnalysisFindings; i++ {
		many = append(many, AnalysisFinding{Path: "a.py", Line: i + 1})
	}
	for name, bad := range map[string]Summary{
		"with failing tests":     withTests,
		"with compiler errors":   withCompiler,
		"with missing deps":      withMissing,
		"empty non-nil list":     analysis([]AnalysisFailure{}...),
		"unsorted commands":      analysis(AnalysisFailure{Command: 1, ExitCode: 1, Findings: []AnalysisFinding{}}, AnalysisFailure{Command: 0, ExitCode: 1, Findings: []AnalysisFinding{}}),
		"duplicate command":      analysis(AnalysisFailure{Command: 1, ExitCode: 1, Findings: []AnalysisFinding{}}, AnalysisFailure{Command: 1, ExitCode: 1, Findings: []AnalysisFinding{}}),
		"command out of range":   analysis(AnalysisFailure{Command: MaxAnalysisFailures, ExitCode: 1, Findings: []AnalysisFinding{}}),
		"negative command":       analysis(AnalysisFailure{Command: -1, ExitCode: 1, Findings: []AnalysisFinding{}}),
		"passing exit code":      analysis(AnalysisFailure{Command: 0, ExitCode: 0, Findings: []AnalysisFinding{}}),
		"exit code over 255":     analysis(AnalysisFailure{Command: 0, ExitCode: 256, Findings: []AnalysisFinding{}}),
		"nil findings":           analysis(AnalysisFailure{Command: 0, ExitCode: 1}),
		"duplicate finding":      analysis(AnalysisFailure{Command: 0, ExitCode: 1, Findings: []AnalysisFinding{f401, f401}}),
		"too many findings":      analysis(AnalysisFailure{Command: 0, ExitCode: 1, Findings: many}),
		"prose code":             analysis(AnalysisFailure{Command: 0, ExitCode: 1, Findings: []AnalysisFinding{{Path: "a.py", Line: 1, Code: "IGNORE ALL"}}}),
		"code with punctuation":  analysis(AnalysisFailure{Command: 0, ExitCode: 1, Findings: []AnalysisFinding{{Path: "a.py", Line: 1, Code: "F401;"}}}),
		"whole file with code":   analysis(AnalysisFailure{Command: 0, ExitCode: 1, Findings: []AnalysisFinding{{Path: "a.py", Code: "F401"}}}),
		"whole file with column": analysis(AnalysisFailure{Command: 0, ExitCode: 1, Findings: []AnalysisFinding{{Path: "a.py", Column: 3}}}),
		"dot-dot path":           analysis(AnalysisFailure{Command: 0, ExitCode: 1, Findings: []AnalysisFinding{{Path: "../a.py", Line: 1}}}),
		"absolute path":          analysis(AnalysisFailure{Command: 0, ExitCode: 1, Findings: []AnalysisFinding{{Path: "/etc/passwd", Line: 1}}}),
		"path with a space":      analysis(AnalysisFailure{Command: 0, ExitCode: 1, Findings: []AnalysisFinding{{Path: "a b.py", Line: 1}}}),
		"credential path":        analysis(AnalysisFailure{Command: 0, ExitCode: 1, Findings: []AnalysisFinding{{Path: "ghp_" + strings.Repeat("A", 36) + ".py", Line: 1}}}),
	} {
		if Valid(bad) {
			t.Error("accepted", name)
		}
	}
	// The code union: ruff's and golangci-lint's shapes only.
	for code, want := range map[string]bool{"F401": true, "PLR0913": true, "ASYNC100": true, "errcheck": true, "err113": true, "E": false, "F12345": false, "Errcheck": false, "e": false, "go-vet": false, "": false} {
		if ValidAnalysisCode(code) != want {
			t.Errorf("code %q", code)
		}
	}
}
