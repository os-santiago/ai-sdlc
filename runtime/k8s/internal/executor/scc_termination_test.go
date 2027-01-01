package executor

import (
	"fmt"
	"strings"
	"testing"
)

// The record carries the original exit code or signal and whether the run
// ended, and parses back to the same values (issue #1030).
func TestSCCTerminationRoundTrip(t *testing.T) {
	for _, want := range []SCCTermination{
		{Label: SCCExitLabel(7)},
		{Label: SCCExitLabel(0), RunEnded: true},
		{Label: SCCExitLabel(255)},
		{Label: SCCSignalLabel("SIGSEGV")},
		{Label: SCCSignalLabel("SIGKILL"), RunEnded: true, Tail: "Error: call failed\n    at run (scc.js:10:3)"},
		{Label: SCCIOHeld}, {Label: SCCOutputLimit}, {Label: SCCStartFailed}, {Label: SCCWaitError},
	} {
		record := FormatSCCTermination(want)
		got, ok := ParseSCCTermination(string(record))
		if !ok || got != want {
			t.Fatalf("%q parsed as %+v %v", record, got, ok)
		}
	}
	if got := string(FormatSCCTermination(SCCTermination{Label: "exit:7"})); got != "ai-sdlc.scc-termination/v1 scc=exit:7 runEnded=false" {
		t.Fatal(got)
	}
}

// The label set is bounded: unknown signals collapse to signal:other, and
// codes outside 0-255 are a wait error.
func TestSCCLabelsAreBounded(t *testing.T) {
	if SCCSignalLabel("SIGRTMIN+3") != "signal:other" || SCCSignalLabel("x y") != "signal:other" || SCCSignalLabel("SIGTERM") != "signal:SIGTERM" {
		t.Fatal("signal label not bounded")
	}
	if SCCExitLabel(-1) != SCCWaitError || SCCExitLabel(256) != SCCWaitError {
		t.Fatal("exit label not bounded")
	}
	for _, label := range []string{"exit:256", "exit:07", "exit:-1", "signal:SIGFOO", "signal:", "crashed", "exit:7 ", ""} {
		if ValidSCCLabel(label) || FormatSCCTermination(SCCTermination{Label: label}) != nil {
			t.Fatal("invalid label accepted", label)
		}
	}
}

// A record SCC or its tools could have written is accepted only in exactly
// the launcher's shape; anything else is dropped whole.
func TestParseSCCTerminationRejectsForgedRecords(t *testing.T) {
	header := "ai-sdlc.scc-termination/v1 scc=exit:7 runEnded=false"
	for name, message := range map[string]string{
		"empty":           "",
		"schema":          "ai-sdlc.scc-termination/v2 scc=exit:7 runEnded=false",
		"label":           "ai-sdlc.scc-termination/v1 scc=exit:999 runEnded=false",
		"flag":            "ai-sdlc.scc-termination/v1 scc=exit:7 runEnded=maybe",
		"extra-field":     header + " note=x",
		"trailing-break":  header + "\n",
		"empty-line":      header + "\na\n\nb",
		"escape":          header + "\n\x1b[2Jcleared",
		"non-ascii":       header + "\ncaf\xc3\xa9",
		"long-line":       header + "\n" + strings.Repeat("a", maxSCCTailLine+1),
		"too-many-lines":  header + strings.Repeat("\nline", MaxSCCTailLines+1),
		"too-many-bytes":  header + strings.Repeat("\n"+strings.Repeat("b", 200), 11),
		"over-kubelet":    strings.Repeat("x", MaxSCCTerminationBytes+1),
		"free-text":       "panic: something",
		"crlf-header":     header + "\r",
		"carriage-return": header + "\nline\r",
	} {
		if got, ok := ParseSCCTermination(message); ok || got != (SCCTermination{}) {
			t.Fatalf("%s accepted: %+v", name, got)
		}
	}
}

// The stderr tail is ANSI-stripped, printable ASCII, redacted and bounded to
// the last MaxSCCTailLines lines and MaxSCCTailBytes bytes.
func TestSCCTailIsSanitizedAndBounded(t *testing.T) {
	credential := "hunter2" + "-correct-horse-battery"
	tail := &stderrTail{}
	for i := range 40 {
		fmt.Fprintf(tail, "line %d\n", i)
	}
	fmt.Fprintf(tail, "\x1b[31mError:\x1b[0m provider\tfailed caf\xc3\xa9\r\n")
	fmt.Fprintf(tail, "password=%s\n", credential)
	fmt.Fprintf(tail, "Authorization: Bearer %s", "abcdefghij"+"klmnopqrstuvwxyz0123")
	got := SanitizeSCCTail(tail.Text())
	lines := strings.Split(got, "\n")
	if len(lines) != MaxSCCTailLines || len(got) > MaxSCCTailBytes {
		t.Fatalf("tail not bounded: %d lines, %d bytes", len(lines), len(got))
	}
	if lines[0] != "line 23" || lines[MaxSCCTailLines-3] != "Error: provider failed caf" {
		t.Fatalf("unexpected tail: %q", got)
	}
	if strings.Contains(got, credential) || strings.Contains(got, "klmnopqrstuvwxyz") || !strings.Contains(got, "[redacted") || strings.ContainsAny(got, "\x1b\r\t") {
		t.Fatalf("tail not sanitized: %q", got)
	}
	if SanitizeSCCTail(got) != got {
		t.Fatal("sanitizing is not idempotent")
	}
	// The whole record fits the kubelet's termination message limit, and a
	// tail of long lines keeps its last lines within the byte bound.
	long := &stderrTail{}
	for range 30 {
		fmt.Fprintf(long, "%s\n", strings.Repeat("word ", 400))
	}
	record := FormatSCCTermination(SCCTermination{Label: "exit:1", Tail: long.Text()})
	parsed, ok := ParseSCCTermination(string(record))
	if !ok || len(record) > MaxSCCTerminationBytes || len(parsed.Tail) > MaxSCCTailBytes || parsed.Tail == "" {
		t.Fatalf("long tail not bounded: %d bytes, ok=%v", len(record), ok)
	}
	for _, line := range strings.Split(parsed.Tail, "\n") {
		if len(line) > maxSCCTailLine {
			t.Fatal("line not bounded", len(line))
		}
	}
}

// A raw line longer than the capture bound loses its partial last word, so a
// credential cut by the bound does not survive as a prefix.
func TestSCCTailDropsTheCutWord(t *testing.T) {
	tail := &stderrTail{}
	fmt.Fprintf(tail, "%s secretvalue%s\nnext", strings.Repeat("a", maxSCCCapturedLine-12), strings.Repeat("z", 100))
	if got := tail.Text(); got != strings.Repeat("a", maxSCCCapturedLine-12)+"\nnext" {
		t.Fatalf("cut line kept its partial word: %q", got[len(got)-20:])
	}
}
