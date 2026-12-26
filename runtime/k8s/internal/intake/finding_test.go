package intake

import (
	"encoding/json"
	"os"
	"testing"
)

// The Go pre-filter and the check's FINDING grammar agree on every line of
// the shared corpus (design L5).
func TestFindingLineGrammarMatchesTheCheck(t *testing.T) {
	raw, err := os.ReadFile("../../../../tools/fixtures/vulnerability-intake/dependency-disposition/finding-lines.json")
	if err != nil {
		t.Fatal(err)
	}
	var corpus struct {
		Lines []struct {
			Line    string `json:"line"`
			Finding bool   `json:"finding"`
		} `json:"lines"`
	}
	if err := json.Unmarshal(raw, &corpus); err != nil || len(corpus.Lines) < 20 {
		t.Fatal("finding corpus unavailable", err)
	}
	matched := 0
	for _, c := range corpus.Lines {
		if findingLine.MatchString(c.Line) != c.Finding {
			t.Errorf("grammar disagrees with the check on %q (check: %v)", c.Line, c.Finding)
		}
		if c.Finding {
			matched++
		}
	}
	if matched == 0 || matched == len(corpus.Lines) {
		t.Fatal("corpus needs both matching and refused lines")
	}
}

func TestReportsFindingReadsVisibleLinesOnly(t *testing.T) {
	const line = "> rest-villains: CVE-2022-22965 critical, package org.springframework:spring-beans, fixed in 5.3.18."
	for body, want := range map[string]bool{
		line:                                  true,
		"Advisory\r\n\r\n  " + line + " \r\n": true,
		"intro\n" + line + "\n":               true,
		"":                                    false,
		"Advisory text with no finding":       false,
		"<!-- ai-sdlc-dependency-check: {\"advisory\":\"CVE-2022-22965\"} -->": false,
		"<!--\n" + line + "\n-->":    false,
		"<!-- " + line + " -->":      false,
		"<!-- open\n" + line:         false,
		"<!-- closed -->\n" + line:   true,
		"<!--\nhidden\n-->\n" + line: true,
		"- " + line:                  false,
		line[:len(line)-1]:           false,
	} {
		if got := reportsFinding(body); got != want {
			t.Errorf("reportsFinding(%q) = %v, want %v", body, got, want)
		}
	}
}
