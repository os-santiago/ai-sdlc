package executor

import (
	"strings"
	"testing"
)

// The termination record carries the syntax gate's first finding only in
// its exact form: a clean repository path and a bounded line. Anything else
// is dropped whole, as every malformed record is.
func TestSCCTerminationCarriesTheSyntaxLocation(t *testing.T) {
	t0 := SCCTermination{Label: "exit:0", SyntaxPath: "src/context_peer/gateway.py", SyntaxLine: 1397, Tail: "warn"}
	raw := FormatSCCTermination(t0)
	if !strings.HasPrefix(string(raw), "ai-sdlc.scc-termination/v1 scc=exit:0 runEnded=false syntax=src/context_peer/gateway.py:1397\n") {
		t.Fatal(string(raw))
	}
	got, ok := ParseSCCTermination(string(raw))
	if !ok || got != t0 {
		t.Fatal(got, ok)
	}
	// Twin: no location, as before.
	if got, ok := ParseSCCTermination("ai-sdlc.scc-termination/v1 scc=exit:0 runEnded=false"); !ok || got.SyntaxPath != "" {
		t.Fatal(got, ok)
	}
	for _, forged := range []string{
		"ai-sdlc.scc-termination/v1 scc=exit:0 runEnded=false syntax=../etc/passwd:1",
		"ai-sdlc.scc-termination/v1 scc=exit:0 runEnded=false syntax=a b.py:1",
		"ai-sdlc.scc-termination/v1 scc=exit:0 runEnded=false syntax=a.py:",
		"ai-sdlc.scc-termination/v1 scc=exit:0 runEnded=false syntax=a.py:01",
		"ai-sdlc.scc-termination/v1 scc=exit:0 runEnded=false syntax=a.py:999999999",
		"ai-sdlc.scc-termination/v1 scc=exit:0 runEnded=false syntax=/abs.py:1",
		"ai-sdlc.scc-termination/v1 scc=exit:0 runEnded=false syntax=" + strings.Repeat("a", MaxSyntaxPathBytes+1) + ":1",
		"ai-sdlc.scc-termination/v1 scc=exit:0 runEnded=false syntax=a.py:1 extra",
	} {
		if _, ok := ParseSCCTermination(forged); ok {
			t.Fatal("accepted", forged)
		}
	}
	if FormatSCCTermination(SCCTermination{Label: "exit:0", SyntaxPath: "../x.py", SyntaxLine: 1}) != nil {
		t.Fatal("formatted an unclean path")
	}
	if !ValidSyntaxLocation("a.py", 0) || ValidSyntaxLocation("a.py", -1) || ValidSyntaxLocation("", 1) {
		t.Fatal("ValidSyntaxLocation")
	}
}
