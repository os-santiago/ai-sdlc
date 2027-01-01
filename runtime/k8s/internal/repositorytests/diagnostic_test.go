package repositorytests

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
)

func diagnosticOf(t *testing.T, output string, literals ...string) string {
	t.Helper()
	tail := &outputTail{}
	// Odd-sized writes split lines across calls, as a pipe does.
	for len(output) > 0 {
		n := min(7, len(output))
		if written, err := tail.Write([]byte(output[:n])); err != nil || written != n {
			t.Fatal("a write must never fail", written, err)
		}
		output = output[n:]
	}
	text := tail.Diagnostic(literals)
	if text != "" && !validDiagnostic(text) {
		t.Fatalf("the runner produced a diagnostic ParseRun refuses: %q", text)
	}
	return text
}

func TestDiagnosticKeepsTheFirstErrorLinesAndTheLastLines(t *testing.T) {
	var out strings.Builder
	out.WriteString("[INFO] Scanning for projects...\n")
	out.WriteString("[ERROR] Non-resolvable import POM: io.quarkiverse.langchain4j:quarkus-langchain4j-bom:pom:1.14.2 (absent)\n")
	for i := 0; i < 5000; i++ {
		fmt.Fprintf(&out, "[INFO] noise %d\n", i)
	}
	for i := 0; i < 30; i++ {
		fmt.Fprintf(&out, "[ERROR] later error %d\n", i)
	}
	out.WriteString("[INFO] BUILD FAILURE\n[ERROR] last line without newline")
	got := diagnosticOf(t, out.String())
	lines := strings.Split(got, "\n")
	if !strings.HasPrefix(lines[0], "[ERROR] Non-resolvable import POM") || !strings.Contains(got, "\n...\n") ||
		lines[len(lines)-1] != "[ERROR] last line without newline" || lines[len(lines)-2] != "[INFO] BUILD FAILURE" {
		t.Fatalf("excerpt = %q", got)
	}
	if strings.Count(got, "[ERROR] later error") > maxErrorLines+maxLastLines || strings.Contains(got, "noise 1\n") {
		t.Fatalf("excerpt is not bounded to its two parts: %q", got)
	}
	if len(got) > MaxDiagnosticBytes {
		t.Fatal("excerpt exceeds its bound", len(got))
	}
}

func TestDiagnosticIsPrintableRedactedAndBounded(t *testing.T) {
	token := "gh" + "p_" + "aB3dE5fG7hJ9kL1mN2pQ4rS6tU8vW0xY2zA4"
	got := diagnosticOf(t, "\x1b[1;31m[ERROR]\x1b[m red \x1b]0;title\x07bell\x00nul\tTab\r\n"+
		"[ERROR] password=hunter2x token "+token+" url https://u:hunter2x@h/x\n"+
		"[ERROR] connect with superbad-db-pass failed\n"+
		"\xff\xfe binary \x7f\n", "superbad-db-pass")
	for _, leak := range []string{"\x1b", "\x00", "\x07", "\t", "\r", "\xff", "hunter2x", token, "superbad-db-pass", "title"} {
		if strings.Contains(got, leak) {
			t.Fatalf("excerpt keeps %q: %q", leak, got)
		}
	}
	if !strings.HasPrefix(got, "[ERROR] red bellnul Tab\n") || !strings.Contains(got, "connect with [redacted] failed") {
		t.Fatalf("excerpt = %q", got)
	}
	// A huge line is cut before sanitizing and loses its partial last word,
	// so a credential cut at the bound cannot leak its prefix.
	// The redacted value shortens the line, so only the cut can drop the Qs.
	long := "[ERROR] password=" + strings.Repeat("x", 990) + " " + strings.Repeat("Q", 2000) + "\n"
	got = diagnosticOf(t, long)
	if got != "[ERROR] password=[redacted]" {
		t.Fatalf("long line = %q", got)
	}
	// A vendor token cut at the capture bound (escapes count towards it) no
	// longer matches its rule; the partial word goes.
	got = diagnosticOf(t, strings.Repeat("\x1b[0m", 250)+"[ERROR] tok "+token+"\n")
	if got != "[ERROR] tok" {
		t.Fatalf("cut token = %q", got)
	}
	got = diagnosticOf(t, "[ERROR] "+strings.Repeat("word ", 100)+"\n")
	if len(got) > maxDiagnosticLine || !strings.HasSuffix(got, " word") {
		t.Fatalf("bounded line = %q", got)
	}
	// Many long lines still fit the whole bound.
	var many strings.Builder
	for i := 0; i < 200; i++ {
		fmt.Fprintf(&many, "[ERROR] %d %s\n", i, strings.Repeat("abc ", 100))
	}
	if got := diagnosticOf(t, many.String()); len(got) > MaxDiagnosticBytes || got == "" {
		t.Fatal("bound", len(got))
	}
	if diagnosticOf(t, "") != "" {
		t.Fatal("no output must give no diagnostic")
	}
}

func TestSanitizeDiagnosticIsIdempotentAndBounded(t *testing.T) {
	text := diagnosticOf(t, "[ERROR] a\n[INFO] b\n")
	if SanitizeDiagnostic(text, nil) != text {
		t.Fatal("not idempotent")
	}
	// The verifier's second pass redacts what a forged excerpt carries.
	if got := SanitizeDiagnostic("[ERROR] QUARKUS_DATASOURCE_PASSWORD=superbad\n\x1b[2Jx", []string{"superbad"}); got != "[ERROR] QUARKUS_DATASOURCE_PASSWORD=[redacted]\nx" {
		t.Fatalf("second pass = %q", got)
	}
	// Redaction can lengthen lines: whole lines are dropped to keep the bound.
	key := "AK" + "IA" + "QWERTYUIOPASDFGH"
	if got := SanitizeDiagnostic(strings.Repeat(key+" "+key+"\n", 120), nil); len(got) > MaxDiagnosticBytes || strings.Contains(got, key) {
		t.Fatal("second pass bound", len(got))
	}
}

func TestSecretLiteralsAreTheSecretNamedEnvValues(t *testing.T) {
	got := SecretLiterals(map[string]string{"QUARKUS_DATASOURCE_PASSWORD": "superbad", "DB_PWD": "superbad-longer", "API_TOKEN": "abc",
		"QUARKUS_DATASOURCE_USERNAME": "superbad-user", "CLIENT_SECRET": "s3cr3t-value", "DB_PASS": "pass-value", "SIGNING_KEY": "key-value",
		"KEYSTORE_TYPE": "pkcs12-type", "PASSWORDLESS_LOGIN": "enabled-value", "TOKEN_ENABLED": "true", "DB_PASSWORD_RETRIES": "123", "apikey": "lower-case-value",
		// Separator-less names: the long words as a suffix, KEY and PASS not.
		"PGPASSWORD": "pg-value", "MYSQLPASSWORD": "my-value", "CLIENTSECRET": "cs-value", "SIGNINGKEY": "sk-value",
		"MONKEY": "monkey-value", "BYPASS": "bypass-value", "COMPASS_MODE": "compass-value",
		// A long number can be a credential.
		"DB_PASSWORD": "12345678"})
	want := "lower-case-value,superbad-longer,s3cr3t-value,pass-value,key-value,12345678,cs-value,my-value,pg-value,sk-value,superbad"
	if strings.Join(got, ",") != want {
		t.Fatal(got)
	}
}

func TestParseRunBoundsTheDiagnostic(t *testing.T) {
	ok := Run{ExitCode: 1, Diagnostic: "[ERROR] a <b> & \"c\"\nlast"}
	raw := ok.Encode()
	if strings.Contains(string(raw), `\u003c`) || !strings.Contains(string(raw), `<b> &`) {
		t.Fatal("HTML escaping inflates the line", string(raw))
	}
	if got, err := ParseRun(raw); err != nil || got.Diagnostic != ok.Diagnostic {
		t.Fatal("round trip", got, err)
	}
	for name, bad := range map[string]Run{
		"passing run":   {ExitCode: 0, Diagnostic: "x"},
		"control":       {ExitCode: 1, Diagnostic: "a\x1bb"},
		"non-ascii":     {ExitCode: 1, Diagnostic: "café"},
		"empty line":    {ExitCode: 1, Diagnostic: "a\n\nb"},
		"trailing line": {ExitCode: 1, Diagnostic: "a\n"},
		"long line":     {ExitCode: 1, Diagnostic: strings.Repeat("a", maxDiagnosticLine+1)},
		"too long":      {ExitCode: 1, Diagnostic: strings.Repeat(strings.Repeat("a", 99)+"\n", 41) + "a"},
	} {
		raw, _ := json.Marshal(bad)
		if _, err := ParseRun(raw); err == nil {
			t.Fatal("accepted", name)
		}
	}
	// No diagnostic keeps the line exactly as before.
	if string(Run{ExitCode: 1}.Encode()) != `{"exitCode":1}` {
		t.Fatal("a run without a diagnostic changed its encoding")
	}
}

// The largest result a runner can write (every test, every analysis code and
// a diagnostic of quotes and backslashes, which JSON doubles) still fits one
// result line.
func TestWorstCaseResultLineFitsTheBound(t *testing.T) {
	r := Run{ExitCode: 255, Tests: map[string]string{}, Analysis: make([]int, project.MaxAnalysisCommands)}
	for i := 0; i < MaxTests; i++ {
		r.Tests[fmt.Sprintf("%064x", i)] = Pass
	}
	var d strings.Builder
	for d.Len()+maxDiagnosticLine+1 <= MaxDiagnosticBytes {
		d.WriteString(strings.Repeat(`"\`, maxDiagnosticLine/2) + "\n")
	}
	d.WriteString(strings.Repeat(`"`, MaxDiagnosticBytes-d.Len()))
	r.Diagnostic = d.String()
	for i := range r.Analysis {
		r.Analysis[i] = 255
	}
	raw := r.Encode()
	if len(raw) > MaxResultBytes {
		t.Fatalf("worst-case line is %d bytes, bound %d", len(raw), MaxResultBytes)
	}
	if _, err := ParseRun(raw); err != nil {
		t.Fatal(err)
	}
}

func TestRunnerKeepsAFailedRunsOutputOnly(t *testing.T) {
	r, _ := runner(t, []string{"/bin/sh", "-c", `echo "[INFO] start"; echo "[ERROR] boom $DB_PASSWORD" >&2; echo "[INFO] BUILD FAILURE"; exit 1`}, "")
	r.Verification.Env = map[string]string{"DB_PASSWORD": "superbad"}
	// Without Diagnose (the cross run) the output stays discarded.
	if got, err := r.Run(context.Background()); err != nil || got.ExitCode != 1 || got.Diagnostic != "" {
		t.Fatalf("a run without Diagnose kept output: %+v %v", got, err)
	}
	r.Diagnose = true
	got, err := r.Run(context.Background())
	if err != nil || got.ExitCode != 1 || got.Diagnostic != "[ERROR] boom [redacted]\n...\n[INFO] start\n[INFO] BUILD FAILURE" {
		t.Fatalf("failed run: %+v %v", got, err)
	}
	if _, err := ParseRun(got.Encode()); err != nil {
		t.Fatal("the runner's line must parse", err)
	}
	r.Verification.Command = []string{"/bin/sh", "-c", `echo "[ERROR] not a failure"; exit 0`}
	if got, err := r.Run(context.Background()); err != nil || got.ExitCode != 0 || got.Diagnostic != "" {
		t.Fatalf("a passing run carries no diagnostic: %+v %v", got, err)
	}
	r.Verification.Command = []string{"/bin/sh", "-c", `exit 2`}
	if got, err := r.Run(context.Background()); err != nil || got.ExitCode != 2 || got.Diagnostic != "" {
		t.Fatalf("a silent failure carries no diagnostic: %+v %v", got, err)
	}
}

// A process the command leaves behind that keeps the output pipe open must
// not turn the command's own exit code into another result.
func TestALeftoverProcessHoldingTheOutputKeepsTheExitCode(t *testing.T) {
	for _, code := range []int{0, 3} {
		r, _ := runner(t, []string{"/bin/sh", "-c", fmt.Sprintf(`setsid sleep 30 >&1 2>&1 & echo "[ERROR] x"; exit %d`, code)}, "")
		r.Diagnose = true
		started := time.Now()
		got, err := r.Run(context.Background())
		if err != nil || got.ExitCode != code || time.Since(started) > 20*time.Second {
			t.Fatalf("exit %d: %+v %v after %s", code, got, err, time.Since(started))
		}
		if code != 0 && got.Diagnostic != "[ERROR] x" {
			t.Fatalf("diagnostic = %q", got.Diagnostic)
		}
	}
}

// Analysis commands keep discarding their output.
func TestAnalysisOutputIsDiscarded(t *testing.T) {
	r, _ := runner(t, []string{"/bin/sh", "-c", "exit 0"}, "")
	if code, _, _, err := r.execute(context.Background(), []string{"/bin/sh", "-c", "echo out; exit 4"}, 5*time.Second, nil); err != nil || code != 4 {
		t.Fatal(code, err)
	}
}

// Memory stays bounded whatever the command writes: one cut line buffer and
// at most maxErrorLines plus maxLastLines kept lines.
func TestOutputTailMemoryIsBounded(t *testing.T) {
	tail := &outputTail{}
	huge := strings.Repeat("[ERROR] x", 1<<17)
	for i := 0; i < 4; i++ {
		tail.Write([]byte(huge))
		if len(tail.line) > maxCapturedLine || !tail.cut {
			t.Fatal("the open line is not bounded", len(tail.line))
		}
	}
	for i := 0; i < 100; i++ {
		tail.Write([]byte(huge + "\n"))
	}
	if len(tail.errors) != maxErrorLines || len(tail.last) != maxLastLines {
		t.Fatal("kept lines are not bounded", len(tail.errors), len(tail.last))
	}
	for _, l := range append(append([]capturedLine{}, tail.errors...), tail.last...) {
		if len(l.text) > maxCapturedLine || !l.cut {
			t.Fatal("a kept line is not bounded", len(l.text))
		}
	}
}

// A cut never leaves the start of a secret-named env value, even one with
// spaces, at the capture bound (escape sequences count towards it) or at
// the sanitized line bound; non-ASCII values are redacted on the bytes the
// command printed.
func TestCutLinesKeepNoPrefixOfALiteral(t *testing.T) {
	literal := "amber meadow silver fox"
	for name, line := range map[string]string{
		"capture bound": strings.Repeat("\x1b[0m", 250) + "[ERROR] " + literal + "\n",
		"line bound":    "[ERROR] " + strings.Repeat("x ", 112) + literal + "\n",
	} {
		got := diagnosticOf(t, line, literal)
		if strings.Contains(got, "amber") || strings.Contains(got, "meadow") {
			t.Fatalf("%s: %q", name, got)
		}
	}
	// A literal split by control bytes is whole after the byte filter.
	if got := diagnosticOf(t, "[ERROR] login super\x00b\x07ad\n", "superbad"); got != "[ERROR] login [redacted]" {
		t.Fatalf("control-split literal: %q", got)
	}
	if got := diagnosticOf(t, "[ERROR] login failed for pässword\n", "pässword"); got != "[ERROR] login failed for [redacted]" {
		t.Fatalf("non-ASCII literal: %q", got)
	}
	// The longest prefix across all literals goes, not the first match.
	line := strings.Repeat("\x1b[0m", 250) + "[ERROR] amber meadow silver\n"
	if got := diagnosticOf(t, line, "meadow zq8vw3lm9xy12", literal); strings.Contains(got, "amber") || strings.Contains(got, "meadow") {
		t.Fatalf("longest prefix: %q", got)
	}
	// An uncut line ending like a literal's start is left alone.
	if got := diagnosticOf(t, "[ERROR] am\n", literal); got != "[ERROR] am" {
		t.Fatalf("uncut line: %q", got)
	}
}

// An error line the head had no room for still shows among the last lines.
func TestComposeKeepsAnErrorLineTheHeadCouldNotShow(t *testing.T) {
	var errors []string
	for i := 0; i < maxErrorLines; i++ {
		errors = append(errors, fmt.Sprintf("[ERROR] Failed to execute goal %02d %s", i, strings.Repeat("y", 170)))
	}
	got := compose(errors, []string{"[INFO] BUILD FAILURE", errors[11]})
	if !strings.HasSuffix(got, "\n"+errors[11]) || strings.Count(got, errors[11]) != 1 || len(got) > MaxDiagnosticBytes {
		t.Fatalf("excerpt = %q", got)
	}
	if got := compose(errors[:1], []string{errors[0], "[INFO] end"}); strings.Count(got, errors[0]) != 1 {
		t.Fatal("a shown error line was repeated")
	}
}

// A command that exits before its deadline keeps its exit code even when a
// leftover process holds the output past the deadline.
func TestAnExitBeforeTheDeadlineIsNotATimeout(t *testing.T) {
	r, _ := runner(t, []string{"/bin/sh", "-c", `setsid sleep 30 >&1 2>&1 & sleep 0.3; exit 3`}, "")
	r.Diagnose = true
	r.Verification.TimeoutSeconds = 1
	if got, err := r.Run(context.Background()); err != nil || got.ExitCode != 3 {
		t.Fatalf("got %+v %v", got, err)
	}
}

// compose never exceeds the bound, whatever the lines: tail only, head only,
// or both, and keeps the end of the tail.
func TestComposeStaysWithinTheTotalBound(t *testing.T) {
	var long []string
	for i := 0; i < 100; i++ {
		long = append(long, fmt.Sprintf("[INFO] %03d %s", i, strings.Repeat("z", 200)))
	}
	for name, got := range map[string]string{
		"tail only": compose(nil, long),
		"head only": compose(long, nil),
		"both":      compose(long[:maxErrorLines], long),
	} {
		if len(got) > MaxDiagnosticBytes || got == "" {
			t.Fatalf("%s: %d bytes", name, len(got))
		}
	}
	if got := compose(nil, long); !strings.HasSuffix(got, long[99]) || strings.Contains(got, long[0]) {
		t.Fatal("the tail must keep its end")
	}
}
