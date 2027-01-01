package reviewresult

import (
	"slices"
	"strings"
	"testing"
)

// Issue #1856: VerdictRefusal names the first verdict rule that refuses a
// final message, from VerdictRefusals, and Verdict accepts exactly the
// messages VerdictRefusal accepts, with the same verdict.
func TestVerdictRefusalNamesTheRuleAndMatchesVerdict(t *testing.T) {
	for _, tc := range []struct{ message, verdict, rule string }{
		{"Checked.\nVERDICT: approve", "approve", ""},
		{"Checked.\n```go\nx := 1\n```\nVERDICT: request_changes\n", "request_changes", ""},
		{"", "", VerdictLength},
		{strings.Repeat("a", 3990) + "\nVERDICT: approve", "", VerdictLength},
		{"Checked.\x00\nVERDICT: approve", "", VerdictControlCharacter},
		{"Checked.\r\nVERDICT: approve", "", VerdictControlCharacter},
		{"Checked \xff\nVERDICT: approve", "", VerdictControlCharacter},
		{"```\nVERDICT: approve", "", VerdictFence},
		{"Use `x` and ``` here\nVERDICT: approve", "", VerdictFence},
		{"Looks fine.", "", VerdictMarkerCount},
		{"VERDICT: approve\nVERDICT: approve", "", VerdictMarkerCount},
		{"Verdict = fine\nVERDICT: approve", "", VerdictMarkerCount},
		{"<!-- x\nVERDICT: approve", "", VerdictHTML},
		{"Checked.\nVERDICT: approve.", "", VerdictLastLine},
		{"Checked.\n**VERDICT: approve**", "", VerdictLastLine},
		{"Checked.\nVERDICT: approve — the work is complete and correct", "", VerdictLastLine},
	} {
		verdict, rule := VerdictRefusal(tc.message)
		if verdict != tc.verdict || rule != tc.rule || (rule != "" && !slices.Contains(VerdictRefusals, rule)) {
			t.Fatalf("%q: %q %q, want %q %q", tc.message, verdict, rule, tc.verdict, tc.rule)
		}
		v, err := Verdict(tc.message)
		if (err == nil) != (rule == "") || v != verdict {
			t.Fatalf("%q: Verdict %q %v diverged from VerdictRefusal", tc.message, v, err)
		}
	}
}
