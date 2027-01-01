package reviewresult

import (
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
)

const conflictMessage = "Criterion 4 asks for a unit test of the tie on level, but the tie is decided by the SQL ORDER BY, which a unit test with a mocked entity cannot observe.\nCRITERION-CONFLICT\nVERDICT: request_changes"

// The criterion-conflict verdict is derived only from a bound request for
// changes whose marker is the last non-empty line before the verdict line
// and appears nowhere else (issue #1022).
func TestCriterionConflictMarker(t *testing.T) {
	for name, c := range map[string]struct {
		result Result
		want   bool
	}{
		"marker":                 {Result{Verdict: "request_changes", FinalMessage: conflictMessage}, true},
		"marker blank line":      {Result{Verdict: "request_changes", FinalMessage: "Why.\nCRITERION-CONFLICT\n\nVERDICT: request_changes"}, true},
		"marker padded":          {Result{Verdict: "request_changes", FinalMessage: "Why.\n  CRITERION-CONFLICT \nVERDICT: request_changes"}, true},
		"scc digest bound":       {Result{Verdict: "request_changes", FinalMessage: conflictMessage, FinalSHA256: authority.Digest([]byte(conflictMessage))}, true},
		"approval":               {Result{Verdict: "approve", FinalMessage: "Why.\nCRITERION-CONFLICT\nVERDICT: approve"}, false},
		"no marker":              {Result{Verdict: "request_changes", FinalMessage: "Add a test.\nVERDICT: request_changes"}, false},
		"marker earlier":         {Result{Verdict: "request_changes", FinalMessage: "CRITERION-CONFLICT\nAdd a test.\nVERDICT: request_changes"}, false},
		"marker twice":           {Result{Verdict: "request_changes", FinalMessage: "CRITERION-CONFLICT\nWhy.\nCRITERION-CONFLICT\nVERDICT: request_changes"}, false},
		"marker quoted twice":    {Result{Verdict: "request_changes", FinalMessage: "> **CRITERION-CONFLICT**\nWhy.\nCRITERION-CONFLICT\nVERDICT: request_changes"}, false},
		"marker emphasized":      {Result{Verdict: "request_changes", FinalMessage: "Why.\n**CRITERION-CONFLICT**\nVERDICT: request_changes"}, false},
		"marker with text":       {Result{Verdict: "request_changes", FinalMessage: "Why.\nCRITERION-CONFLICT: criterion 4\nVERDICT: request_changes"}, false},
		"marker lower case":      {Result{Verdict: "request_changes", FinalMessage: "Why.\ncriterion-conflict\nVERDICT: request_changes"}, false},
		"marker only":            {Result{Verdict: "request_changes", FinalMessage: "CRITERION-CONFLICT\nVERDICT: request_changes"}, false},
		"marker quoted with tab": {Result{Verdict: "request_changes", FinalMessage: "Why.\n>\tCRITERION-CONFLICT\nCRITERION-CONFLICT\nVERDICT: request_changes"}, false},
		"marker blank before":    {Result{Verdict: "request_changes", FinalMessage: "\n  \nCRITERION-CONFLICT\nVERDICT: request_changes"}, false},
		"withheld":               {Result{Verdict: "request_changes", FinalMessage: WithheldFeedback, FinalSHA256: authority.Digest([]byte(conflictMessage))}, false},
		"redacted text unbound":  {Result{Verdict: "request_changes", FinalMessage: conflictMessage, FinalSHA256: authority.Digest([]byte("other"))}, false},
	} {
		if got := c.result.CriterionConflict(); got != c.want {
			t.Fatal(name, got)
		}
	}
}

// Only the strict form marks an approval, so it is refused; a marker
// mentioned any other way, such as a "## Criterion-conflict" heading
// followed by "None.", leaves a sound approval alone.
func TestMarkerLineTrimsWhitespaceAndMarksTogether(t *testing.T) {
	for _, line := range []string{">\tCRITERION-CONFLICT", "> CRITERION-CONFLICT", "\t-\t**criterion-conflict**\t", "#\u00a0CRITERION-CONFLICT",
		"+ CRITERION-CONFLICT", "- CRITERION-CONFLICT", "* CRITERION-CONFLICT", "1. CRITERION-CONFLICT", "12) criterion-conflict", "> 1. **CRITERION-CONFLICT**"} {
		if !markerLine(line) {
			t.Fatalf("%q is not a marker line", line)
		}
	}
	for _, line := range []string{"CRITERION-CONFLICT here", "1.5 CRITERION-CONFLICTS", "No CRITERION-CONFLICT", ""} {
		if markerLine(line) {
			t.Fatalf("%q is a marker line", line)
		}
	}
	// A listed earlier marker, in any list form, voids the strict form, so
	// the request for changes keeps the repair path.
	for _, prefix := range []string{"+ ", "- ", "* ", "1. ", "1) "} {
		if strictMarker("Why.\n"+prefix+"CRITERION-CONFLICT\nCRITERION-CONFLICT\nVERDICT: request_changes", "VERDICT: request_changes") {
			t.Fatalf("an earlier %q marker kept the strict form", prefix)
		}
	}
}

func TestMarksCriterionConflict(t *testing.T) {
	for message, want := range map[string]bool{
		"Fine.\nVERDICT: approve":                                           false,
		"Fine.\nCRITERION-CONFLICT\nVERDICT: approve":                       true,
		"Fine.\nCRITERION-CONFLICT\n\nVERDICT: approve":                     true,
		"CRITERION-CONFLICT\nVERDICT: approve":                              true,
		"Why.\n>\tCRITERION-CONFLICT\nCRITERION-CONFLICT\nVERDICT: approve": true,
		"Fine.\n>\tCRITERION-CONFLICT\nVERDICT: approve":                    false,
		"Fine.\n**criterion-conflict**\nVERDICT: approve":                   false,
		"Fine.\n> CRITERION-CONFLICT\nVERDICT: approve":                     false,
		"## Criterion-conflict\nNone.\nVERDICT: approve":                    false,
		"Checked.\n## Criterion-conflict\nNone.\n\nVERDICT: approve":        false,
		"No CRITERION-CONFLICT here.\nVERDICT: approve":                     false,
		"Fine.\nCRITERION-CONFLICT\nVERDICT: request_changes":               false,
	} {
		if MarksCriterionConflict(message) != want {
			t.Fatal(message)
		}
	}
}
