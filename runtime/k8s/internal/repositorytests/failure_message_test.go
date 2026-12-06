package repositorytests

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/failuresummary"
)

// Real compiler output: Maven's javac lines (with their continuation lines
// and the repeat in the goal failure), Go's and tsc's. Each location keeps
// the message on its own line, bounded; continuation lines are never read.
func TestCompilerMessagesFromJavacGoAndTsc(t *testing.T) {
	const ws = "/workspaces/repository"
	hero := ws + "/rest-heroes/src/main/java/io/quarkus/sample/heroes/hero/rest/HeroResource.java"
	long := "incompatible types: io.smallrye.mutiny.Uni<java.util.List<io.quarkus.sample.heroes.hero.Hero>> cannot be converted to java.util.List<io.quarkus.sample.heroes.hero.Hero>"
	javac := collect(ws,
		"[INFO] -------------------------------------------------------------",
		"[ERROR] COMPILATION ERROR : ",
		"[ERROR] "+hero+":[87,25] cannot find symbol",
		"  symbol:   method findRandomHero()",
		"  location: variable service of type io.quarkus.sample.heroes.hero.service.HeroService",
		"[ERROR] "+hero+":[95,33] "+long,
		"[INFO] 2 errors",
		"[ERROR] Failed to execute goal org.apache.maven.plugins:maven-compiler-plugin:3.13.0:compile (default-compile) on project rest-heroes: Compilation failure: Compilation failure: ",
		"[ERROR] "+hero+":[87,25] cannot find symbol",
	)
	path := "rest-heroes/src/main/java/io/quarkus/sample/heroes/hero/rest/HeroResource.java"
	want := []SourceLocation{{Path: path, Line: 87, Column: 25, Message: "cannot find symbol"}, {Path: path, Line: 95, Column: 33, Message: long[:failuresummary.MaxMessage]}}
	if !reflect.DeepEqual(javac.CompilerErrors, want) || !javac.Truncated || !ValidFailureSummary(*javac) {
		t.Fatalf("javac: %+v", javac)
	}
	golang := collect(ws,
		"# example.com/app/pkg",
		"pkg/words.go:12:9: cannot use n (variable of type int) as string value in return statement",
		ws+"/pkg/words.go:3:2: \"strings\" imported and not used",
	)
	if want := []SourceLocation{{Path: "pkg/words.go", Line: 12, Column: 9, Message: "cannot use n (variable of type int) as string value in return statement"}, {Path: "pkg/words.go", Line: 3, Column: 2, Message: `"strings" imported and not used`}}; !reflect.DeepEqual(golang.CompilerErrors, want) || golang.Truncated {
		t.Fatalf("go: %+v", golang)
	}
	tsc := collect(ws,
		"src/words.ts(4,7): error TS2322: Type 'string' is not assignable to type 'number'.",
		"src/main.tsx(1,20): error TS2307: Cannot find module '"+ws+"/src/missing' or its corresponding type declarations.",
	)
	if want := []SourceLocation{{Path: "src/words.ts", Line: 4, Column: 7, Message: "TS2322: Type 'string' is not assignable to type 'number'."}, {Path: "src/main.tsx", Line: 1, Column: 20, Message: "TS2307: Cannot find module 'src/missing' or its corresponding type declarations."}}; !reflect.DeepEqual(tsc.CompilerErrors, want) || tsc.Truncated {
		t.Fatalf("tsc: %+v", tsc)
	}
	// A location without a message keeps the location only, unmarked.
	if bare := collect(ws, "[ERROR] "+hero+":[1,1]"); len(bare.CompilerErrors) != 1 || bare.CompilerErrors[0].Message != "" || bare.Truncated {
		t.Fatalf("bare location: %+v", bare)
	}
}

// Messages outside the charset are dropped (the location stays) and marked;
// the entry count bound still holds; the summary stays within the encoded
// bound however large the messages are.
func TestCompilerMessageBounds(t *testing.T) {
	s := collect("/w",
		"[ERROR] /w/A.java:[1,1] uses a `backtick`",
		"[ERROR] /w/A.java:[2,1] café",
		"[ERROR] /w/A.java:[3,1] tab\tseparated   words",
		"[ERROR] /w/A.java:[4,1] "+strings.Repeat("a", 300),
		"[ERROR] /w/A.java:[5,1] ok",
		"[ERROR] /w/A.java:[6,1] beyond the count",
	)
	want := []string{"", "", "tab separated words", strings.Repeat("a", failuresummary.MaxMessage), "ok"}
	if len(s.CompilerErrors) != MaxCompilerErrors || !s.Truncated {
		t.Fatalf("bounds: %+v", s)
	}
	for i, l := range s.CompilerErrors {
		if l.Line != i+1 || l.Message != want[i] {
			t.Fatalf("entry %d: %+v", i, l)
		}
	}
	var lines []string
	for i := 1; i <= MaxCompilerErrors; i++ {
		lines = append(lines, "[ERROR] /w/"+strings.Repeat("p", 190)+".java:["+strings.Repeat("9", 7)+","+string(rune('0'+i))+"] "+strings.Repeat("<>", 100))
	}
	s = collect("/w", lines...)
	raw, _ := json.Marshal(s)
	if len(raw) > failuresummary.MaxEncodedBytes || !ValidFailureSummary(*s) || !s.Truncated || len(s.CompilerErrors) != MaxCompilerErrors || s.CompilerErrors[MaxCompilerErrors-1].Message != "" {
		t.Fatalf("encoded bound: %d bytes, %+v", len(raw), s)
	}
	if r := (Run{ExitCode: 1, Failure: s}); !reflect.DeepEqual(mustParse(t, r).Failure, s) {
		t.Fatal("the bounded summary must parse")
	}
}

func mustParse(t *testing.T, r Run) Run {
	t.Helper()
	parsed, err := ParseRun(r.Encode())
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

// A message with a credential-shaped part or a manifest secret is dropped,
// keeping its location, by the runner and by FilterFailureSummary; a secret
// that a cut at MaxMessage would hide or split is still found.
func TestCompilerMessagesWithSecretsAreDropped(t *testing.T) {
	token := "ghp_" + strings.Repeat("A1b2", 9)
	literals := SecretLiterals(map[string]string{"DB_PASSWORD": "Sup3rS3cretValue"})
	f := newFailureCollector("/w", literals)
	tail := &outputTail{failure: f}
	// pad is plain words, so only the secret can make a message sensitive.
	pad := func(n int) string { return strings.Repeat("ab ", n/3) + strings.Repeat("c", n%3) }
	straddle := pad(failuresummary.MaxMessage-6) + " Sup3rS3cretValue"
	encoded := pad(failuresummary.MaxMessage-21) + " " + strings.Repeat("Zm9vYmFy", 6)
	// Kept after the cut alone, either would pass the check.
	for _, raw := range []string{straddle, encoded} {
		if kept, _ := failuresummary.CleanMessage(raw); kept == "" || SensitiveFailureEntry(kept, literals) || !SensitiveFailureEntry(raw, literals) {
			t.Fatalf("fixture does not exercise the cut: %q", kept)
		}
	}
	for _, line := range []string{
		"[ERROR] /w/A.java:[1,1] cannot find symbol " + token,
		"[ERROR] /w/A.java:[2,1] expected Sup3rS3cretValue",
		// The literal straddles the cut: only "Sup3r" would be kept.
		"[ERROR] /w/A.java:[3,1] " + straddle,
		// A long encoded run cut below the scanner's threshold.
		"[ERROR] /w/A.java:[4,1] " + encoded,
		"[ERROR] /w/A.java:[5,1] plain",
	} {
		_, _ = tail.Write([]byte(line + "\n"))
	}
	tail.flush()
	s := f.summary()
	if len(s.CompilerErrors) != 5 || !s.Truncated || !ValidFailureSummary(*s) {
		t.Fatalf("summary %+v", s)
	}
	for i, l := range s.CompilerErrors[:4] {
		if l.Message != "" {
			t.Fatalf("secret message %d kept: %q", i, l.Message)
		}
	}
	if s.CompilerErrors[4].Message != "plain" {
		t.Fatal("plain message dropped")
	}
	filtered := FilterFailureSummary(FailureSummary{FailingTests: []string{}, CompilerErrors: []SourceLocation{{Path: "A.java", Line: 1, Message: "expected Sup3rS3cretValue"}, {Path: "A.java", Line: 2, Message: "ok"}}}, literals)
	if want := []SourceLocation{{Path: "A.java", Line: 1}, {Path: "A.java", Line: 2, Message: "ok"}}; !reflect.DeepEqual(filtered.CompilerErrors, want) || !filtered.Truncated || !ValidFailureSummary(filtered) {
		t.Fatalf("filter: %+v", filtered)
	}
	if ValidFailureSummary(FailureSummary{FailingTests: []string{}, CompilerErrors: []SourceLocation{{Path: "A.java", Line: 1, Message: "x " + token}}}) {
		t.Fatal("a token-shaped message was valid")
	}
}

// surefireFailures is a surefire report as Quarkus' RestAssured, AssertJ and
// an unexpected exception write it (issue 1019).
const surefireFailures = `<?xml version="1.0" encoding="UTF-8"?>
<testsuite name="io.v.VillainTest" tests="4" errors="1" skipped="0" failures="2">
  <testcase name="shouldGetStrongest" classname="io.v.VillainTest" time="0.5">
    <failure message="1 expectation failed.&#10;JSON path name doesn&apos;t match.&#10;Expected: is &quot;Darth Vader&quot;&#10;  Actual: Palpatine&#10;" type="java.lang.AssertionError"><![CDATA[java.lang.AssertionError: 
1 expectation failed.
JSON path name doesn't match.
Expected: is "Darth Vader"
  Actual: Palpatine

	at java.base/jdk.internal.reflect.DirectConstructorHandleAccessor.newInstance(DirectConstructorHandleAccessor.java:62)
	at io.restassured.internal.ResponseSpecificationImpl.assertThat(ResponseSpecificationImpl.groovy:1)
	at io.v.VillainTest.shouldGetStrongest(VillainTest.java:26)
	at java.base/java.lang.reflect.Method.invoke(Method.java:580)
]]></failure>
    <system-out><![CDATA[2026-12-06 INFO output]]></system-out>
  </testcase>
  <testcase name="assertj" classname="io.v.VillainTest" time="0.1">
    <failure message="&#10;expected: 3&#10; but was: 2" type="org.opentest4j.AssertionFailedError">org.opentest4j.AssertionFailedError: 
expected: 3
 but was: 2
	at io.v.VillainTest.assertj(VillainTest.java:40)
</failure>
  </testcase>
  <testcase name="boom" classname="io.v.VillainTest" time="0.1">
    <error type="java.lang.NullPointerException"><![CDATA[java.lang.NullPointerException: Cannot invoke "String.length()" because "s" is null
	at a.b.C.m1(C.java:1)
	at a.b.C.m2(C.java:2)
	at io.v.VillainTest.boom(VillainTest.java:51)
Caused by: java.lang.IllegalStateException: inner
	... 3 more
]]></error>
  </testcase>
  <testcase name="ok" classname="io.v.VillainTest" time="0.1"/>
</testsuite>
`

func summarizeReport(t *testing.T, report string, literals []string) *FailureSummary {
	t.Helper()
	f := newFailureCollector("/workspaces/repository", literals)
	if _, err := parseJUnitClasses(strings.NewReader(report), f.failingCase, nil); err != nil {
		t.Fatal(err)
	}
	s := f.summary()
	if !ValidFailureSummary(*s) {
		t.Fatalf("invalid summary %+v", s)
	}
	return s
}

// A RestAssured multi-line message, an AssertJ message and an error with a
// stack trace: the message attribute (or the body's first lines that are not
// frames), then the test's own frame.
func TestFailureMessagesFromSurefireReports(t *testing.T) {
	s := summarizeReport(t, surefireFailures, nil)
	want := []failuresummary.TestFailure{
		{Test: "io.v.VillainTest.assertj", Type: "org.opentest4j.AssertionFailedError",
			Message: "expected: 3\nbut was: 2\nat io.v.VillainTest.assertj(VillainTest.java:40)"},
		{Test: "io.v.VillainTest.boom", Type: "java.lang.NullPointerException",
			Message: "java.lang.NullPointerException: Cannot invoke \"String.length()\" because \"s\" is null\nCaused by: java.lang.IllegalStateException: inner\nat io.v.VillainTest.boom(VillainTest.java:51)"},
		{Test: "io.v.VillainTest.shouldGetStrongest", Type: "java.lang.AssertionError",
			Message: "1 expectation failed.\nJSON path name doesn't match.\nExpected: is \"Darth Vader\"\nActual: Palpatine\nat io.v.VillainTest.shouldGetStrongest(VillainTest.java:26)"},
	}
	if !reflect.DeepEqual(s.FailureMessages, want) || s.Truncated {
		t.Fatalf("messages %#v truncated %v", s.FailureMessages, s.Truncated)
	}
	// The same report parsed without a summary yields the same statuses.
	plain, err := ParseJUnit(strings.NewReader(surefireFailures))
	withMessages, err2 := parseJUnitClasses(strings.NewReader(surefireFailures), func(string, string, caseFailure) {}, nil)
	if err != nil || err2 != nil || !reflect.DeepEqual(plain, withMessages) {
		t.Fatal("capturing failures changed the parse", err, err2)
	}
}

// Messages are cleaned (terminal escapes, non-ASCII, backslash, backtick,
// spaces), bounded in lines and bytes, and the captured body is bounded
// while the parse still reads the whole report.
func TestFailureMessageBoundsAndCleaning(t *testing.T) {
	lines := make([]string, 20)
	for i := range lines {
		lines[i] = fmt.Sprintf("line %d", i)
	}
	report := `<testsuite name="s">` +
		`<testcase classname="a.B" name="esc"><failure message="&#27;[31mred&#27;[0m  &#233;\x` + "`" + `tab&#9;x"/></testcase>` +
		`<testcase classname="a.B" name="lines"><failure message="` + strings.Join(lines, "&#10;") + `"/></testcase>` +
		`<testcase classname="a.B" name="long"><failure message="` + strings.Repeat("y", 5000) + `"/></testcase>` +
		`<testcase classname="a.B" name="body"><failure>` + strings.Repeat("z", 2*MaxFailureCaptureBytes) + `<nested>skip me</nested>more</failure></testcase>` +
		`</testsuite>`
	s := summarizeReport(t, report, nil)
	got := map[string]string{}
	for _, m := range s.FailureMessages {
		got[m.Test] = m.Message
	}
	if got["a.B.esc"] != "red ?x?tab x" || got["a.B.lines"] != strings.Join(lines[:failuresummary.MaxTestMessageLines], "\n") ||
		got["a.B.long"] != strings.Repeat("y", failuresummary.MaxTestMessage) || got["a.B.body"] != strings.Repeat("z", failuresummary.MaxTestMessage) || !s.Truncated {
		t.Fatalf("%q truncated %v", got, s.Truncated)
	}
	// Eight long messages exceed the encoded bound: the last are dropped.
	var many strings.Builder
	many.WriteString(`<testsuite name="s">`)
	for i := 0; i < 10; i++ {
		fmt.Fprintf(&many, `<testcase classname="a.B" name="t%d"><failure message="%s"/></testcase>`, i, strings.Repeat("&lt;q&gt; ", 60))
	}
	many.WriteString(`</testsuite>`)
	s = summarizeReport(t, many.String(), nil)
	if len(s.FailingTests) != MaxFailingTests || len(s.FailureMessages) == 0 || len(s.FailureMessages) >= MaxFailingTests || !s.Truncated {
		t.Fatalf("bounded messages: %d names, %d messages, truncated %v", len(s.FailingTests), len(s.FailureMessages), s.Truncated)
	}
	if raw, _ := json.Marshal(s); len(raw) > failuresummary.MaxEncodedBytes {
		t.Fatal("over the encoded bound", len(raw))
	}
}

// A message or type carrying a secret is dropped (the name stays), and the
// filter applies the manifest's literals again.
func TestFailureMessageSecretsAreDropped(t *testing.T) {
	report := `<testsuite name="s">` +
		`<testcase classname="a.B" name="token"><failure message="got ghp_` + strings.Repeat("A", 36) + `" type="T"/></testcase>` +
		`<testcase classname="a.B" name="literal"><failure message="password is Sup3rS3cretValue" type="T"/></testcase>` +
		`<testcase classname="a.B" name="plain"><failure message="expected 1" type="T"/></testcase>` +
		`</testsuite>`
	s := summarizeReport(t, report, []string{"Sup3rS3cretValue"})
	if len(s.FailingTests) != 3 || len(s.FailureMessages) != 1 || s.FailureMessages[0].Test != "a.B.plain" || !s.Truncated {
		t.Fatalf("%+v", s)
	}
	unfiltered := summarizeReport(t, report, nil)
	filtered := FilterFailureSummary(*unfiltered, []string{"expected 1", "Sup3rS3cretValue"})
	if len(filtered.FailingTests) != 3 || len(filtered.FailureMessages) != 0 || !filtered.Truncated || !ValidFailureSummary(filtered) {
		t.Fatalf("filtered %+v", filtered)
	}
}

// Every loss marks the summary truncated: a byte the cleaner removes, body
// lines beyond the line bound, and a capture cut at MaxFailureCaptureBytes;
// a message kept whole does not.
func TestFailureMessageLossesMarkTruncated(t *testing.T) {
	one := func(failure string) *FailureSummary {
		return summarizeReport(t, `<testsuite name="s"><testcase classname="a.B" name="t">`+failure+`</testcase></testsuite>`, nil)
	}
	if s := one(`<failure message="expected 1 but was 2"/>`); s.Truncated || len(s.FailureMessages) != 1 {
		t.Fatalf("whole message: %+v", s)
	}
	if s := one(`<failure message="expected caf&#233;"/>`); !s.Truncated || s.FailureMessages[0].Message != "expected caf" {
		t.Fatalf("removed byte: %+v", s)
	}
	if s := one("<failure>1\n2\n3\n4\n5\n6\n7</failure>"); !s.Truncated || s.FailureMessages[0].Message != "1\n2\n3\n4\n5\n6" {
		t.Fatalf("dropped body line: %+v", s)
	}
	if s := one("<failure>1\n2\n3\n4\n5\n6</failure>"); s.Truncated {
		t.Fatalf("six body lines are whole: %+v", s)
	}
	if s := one(`<failure message="` + strings.Repeat(" ", MaxFailureCaptureBytes) + `expected 1 but was 2"/>`); !s.Truncated || len(s.FailureMessages) != 0 {
		t.Fatalf("cut capture: %+v", s)
	}
}
