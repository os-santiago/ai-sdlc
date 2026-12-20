package reviewresult

import (
	"slices"
	"strings"
	"testing"
)

func changes(lines ...string) Result {
	return Result{Verdict: "request_changes", FinalMessage: strings.Join(append(lines, "VERDICT: request_changes"), "\n")}
}

// Issue #1504: only whole lines in the fixed form, with values from the
// closed sets, become findings; everything else in the reviewer's text is
// ignored, and an approval or withheld text has none.
func TestFindingsAreOnlyTheFixedEnumeratedLines(t *testing.T) {
	got := Findings(changes(
		"FINDING criterion=1 category=criterion-unmet severity=blocking",
		"  FINDING criterion=3 category=missing-test severity=major\t",
		"FINDING criterion=0 category=security severity=minor",
		"FINDING criterion=4 category=defect severity=major",
		"FINDING criterion=1 category=criterion-unmet severity=blocking",
		"The endpoint returns 500 for an empty name.",
	), 3)
	want := []Finding{{1, "criterion-unmet", "blocking"}, {3, "missing-test", "major"}, {0, "security", "minor"}, {0, "defect", "major"}}
	if !slices.Equal(got, want) {
		t.Fatalf("%+v", got)
	}
	for name, line := range map[string]string{
		"lower case":         "finding criterion=1 category=defect severity=major",
		"bullet":             "- FINDING criterion=1 category=defect severity=major",
		"emphasis":           "**FINDING criterion=1 category=defect severity=major**",
		"unknown category":   "FINDING criterion=1 category=style severity=major",
		"unknown severity":   "FINDING criterion=1 category=defect severity=critical",
		"order":              "FINDING category=defect criterion=1 severity=major",
		"extra text":         "FINDING criterion=1 category=defect severity=major because of X",
		"path":               "FINDING criterion=1 category=defect severity=major path=src/A.java",
		"leading zero":       "FINDING criterion=01 category=defect severity=major",
		"three digits":       "FINDING criterion=100 category=defect severity=major",
		"negative":           "FINDING criterion=-1 category=defect severity=major",
		"double space":       "FINDING  criterion=1 category=defect severity=major",
		"colon":              "FINDING: criterion=1 category=defect severity=major",
		"upper-case value":   "FINDING criterion=1 category=Defect severity=major",
		"empty category":     "FINDING criterion=1 category= severity=major",
		"unicode":            "FINDING criterion=１ category=defect severity=major",
		"quoted in sentence": "The reviewer wrote FINDING criterion=1 category=defect severity=major",
	} {
		if got := Findings(changes(line), 5); got != nil {
			t.Errorf("%s: %+v", name, got)
		}
	}
	// Lines inside a code fence are quoted, never findings.
	if got := Findings(changes("```", "FINDING criterion=1 category=defect severity=major", "```"), 2); got != nil {
		t.Fatalf("fenced %+v", got)
	}
	// At most MaxFindings, in the reviewer's order.
	var many []string
	for i := 1; i <= 12; i++ {
		many = append(many, "FINDING criterion="+strings.Repeat("1", 1)+" category="+FindingCategories[i%len(FindingCategories)]+" severity="+FindingSeverities[i%len(FindingSeverities)])
	}
	if got := Findings(changes(many...), 1); len(got) != MaxFindings || got[0].Category != FindingCategories[1] {
		t.Fatalf("bound %+v", got)
	}
	line := "FINDING criterion=1 category=defect severity=major"
	if Findings(Result{Verdict: "approve", FinalMessage: line + "\nVERDICT: approve"}, 2) != nil {
		t.Fatal("approval findings")
	}
	if Findings(Result{Verdict: "request_changes", FinalMessage: WithheldFeedback}, 2) != nil {
		t.Fatal("withheld findings")
	}
	// No criteria: every finding names none.
	if got := Findings(changes(line), 0); len(got) != 1 || got[0].Criterion != 0 {
		t.Fatalf("no criteria %+v", got)
	}
	for _, f := range want {
		if !f.Valid() {
			t.Fatal("invalid", f)
		}
	}
	for _, f := range []Finding{{-1, "defect", "major"}, {100, "defect", "major"}, {1, "style", "major"}, {1, "defect", ""}} {
		if f.Valid() {
			t.Fatal("valid", f)
		}
	}
}

// Generated mutations of a valid finding line (issue #1504, AGENTS.md
// parser rule): surrounding whitespace is the only accepted change; every
// insertion, deletion, case change, quote, escape or malformed byte inside
// the line is refused, so no mutation becomes a false accept.
func TestFindingLineMutationsAreRefused(t *testing.T) {
	const valid = "FINDING criterion=2 category=missing-test severity=major"
	accepted, refused := 0, 0
	check := func(line string, want bool) {
		t.Helper()
		got := Findings(changes(line), 5) != nil
		if got != want {
			t.Errorf("%q: accepted=%v", line, got)
		}
		if got {
			accepted++
		} else {
			refused++
		}
	}
	for _, pad := range []string{" ", "\t", "  \t"} {
		check(pad+valid, true)
		check(valid+pad, true)
	}
	inserts := []string{" ", "\t", "\"", "'", "`", "\\", "*", "_", "-", ":", "=", "\x00", "\xff", "é", "A", "0"}
	for i := 1; i < len(valid); i++ {
		for _, ins := range inserts {
			mutated := valid[:i] + ins + valid[i:]
			// Inserting a digit or letter can still spell a valid line
			// (criterion=20, or a category that is still in the set);
			// judge those by the closed sets, never by the parser.
			if ins == "0" && i == len("FINDING criterion=2") {
				check(mutated, true)
				continue
			}
			check(mutated, false)
		}
		check(valid[:i-1]+valid[i:], false)
		if c := valid[i]; c >= 'a' && c <= 'z' {
			check(valid[:i]+strings.ToUpper(string(c))+valid[i+1:], false)
		}
	}
	t.Logf("finding line mutations: %d accepted (whitespace padding and criterion=20), %d refused", accepted, refused)
}

// Fenced code blocks are tracked as CommonMark does (Codex audit of
// PR #1532): a fence opens on a run of at least three backticks or tildes
// after at most three spaces of indentation, and only a run of the same
// character, at least as long, with nothing after it but whitespace closes
// it. A finding quoted inside any fence is ignored; a real finding after
// the block is recorded. Findings never change the verdict: the strict
// Verdict rule still accepts only the canonical fences and refuses the
// others, exactly as before.
func TestFindingsTrackCommonMarkFences(t *testing.T) {
	const quoted = "FINDING criterion=1 category=defect severity=major"
	const real = "FINDING criterion=2 category=missing-test severity=blocking"
	want := []Finding{{2, "missing-test", "blocking"}}
	for name, c := range map[string]struct {
		block     []string
		canonical bool
	}{
		"backticks":                       {[]string{"```", quoted, "```"}, true},
		"tildes":                          {[]string{"~~~", quoted, "~~~"}, true},
		"info string":                     {[]string{"```go", quoted, "```"}, true},
		"indented tildes":                 {[]string{"  ~~~", quoted, "  ~~~"}, false},
		"indented three":                  {[]string{"   ```", quoted, "   ```"}, false},
		"longer opening, shorter inside":  {[]string{"````", "```", quoted, "````"}, false},
		"longer tildes, shorter inside":   {[]string{"~~~~~", "~~~~", quoted, "~~~~~"}, false},
		"other delimiter inside tildes":   {[]string{"~~~", "```", quoted, "```", "~~~"}, false},
		"other delimiter inside ticks":    {[]string{"```", "~~~", quoted, "~~~", "```"}, false},
		"text after closing run inside":   {[]string{"```", "``` not a close", quoted, "```"}, false},
		"closed by a longer run":          {[]string{"~~~", quoted, "~~~~~~"}, false},
		"closing with trailing space":     {[]string{"```", quoted, "```  \t"}, false},
		"closing indented differently":    {[]string{"```", quoted, "   ```"}, false},
		"four-space line inside is quote": {[]string{"```", "    ```", quoted, "```"}, false},
	} {
		message := changes(append(c.block, real)...)
		if got := Findings(message, 3); !slices.Equal(got, want) {
			t.Errorf("%s: findings %+v", name, got)
		}
		verdict, err := Verdict(message.FinalMessage)
		if c.canonical != (err == nil && verdict == "request_changes") {
			t.Errorf("%s: verdict %q %v", name, verdict, err)
		}
	}
	// A line that is not a fence leaves the finding after it parsed: a
	// short run, a run indented four spaces or a tab (an indented code
	// line), and a backtick run whose info string holds a backtick.
	for name, line := range map[string]string{
		"two backticks": "``",
		"two tildes":    "~~",
		"four spaces":   "    ```",
		"tab":           "\t~~~",
		"inline code":   "``` a`b",
	} {
		if got := Findings(changes(line, real), 3); !slices.Equal(got, want) {
			t.Errorf("%s: findings %+v", name, got)
		}
	}
	// An unclosed fence quotes everything after it.
	for _, opening := range []string{"```", "~~~", "  ````"} {
		if got := Findings(changes(opening, real), 3); got != nil {
			t.Errorf("unclosed %q: findings %+v", opening, got)
		}
	}
	// The outcome never depends on findings: an approval still has none
	// and a withheld request for changes still has none.
	if Findings(Result{Verdict: "approve", FinalMessage: real + "\nVERDICT: approve"}, 3) != nil {
		t.Fatal("approval findings")
	}
}
