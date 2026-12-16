package admissionfeedback

import (
	"context"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// The scope-fit codes (spec/definition-of-ready.md RD5): needs-split and
// scope-out-of-bounds block, split-suggested and path-outside-scope advise.
func TestScopeFitCodes(t *testing.T) {
	for _, c := range []Code{NeedsSplit, ScopeOutOfBounds} {
		if Advisory(string(c)) || !Valid(string(c)) {
			t.Fatal("blocking scope code", c)
		}
	}
	for _, c := range []Code{SplitSuggested, PathOutsideScope} {
		if !Advisory(string(c)) || !Valid(string(c)) {
			t.Fatal("advisory scope code", c)
		}
	}
	// The widest blocking set (every blocking code but the ineligible one)
	// still fits one journal row.
	var blocking []string
	for _, c := range allCodes() {
		if c != string(Ineligible) && !Advisory(c) {
			blocking = append(blocking, c)
		}
	}
	if got, err := Normalize(blocking); err != nil || len(got) > MaxCodes {
		t.Fatal(len(blocking), err)
	}
}

// The NeedsSplit reason carries only valid surface names and parses back
// only when it is exactly what SplitReason renders.
func TestSplitReasonRoundTrip(t *testing.T) {
	names := []string{"rest-heroes", "rest-villains", "rest-fights"}
	reason := SplitReason(names)
	if got := SplitSurfaces([]string{"Issue is too short to implement safely.", reason}); strings.Join(got, ",") != "rest-heroes,rest-villains,rest-fights" {
		t.Fatal(got)
	}
	// Invalid names are dropped, duplicates collapse, and the list is bounded.
	dirty := SplitReason([]string{"ok/name", "../up", "`x`", "a b", ".hidden", "ok/name", "", "x/../y", strings.Repeat("z", 161)})
	if got := SplitSurfaces([]string{dirty}); len(got) != 1 || got[0] != "ok/name" {
		t.Fatal(dirty, got)
	}
	var many []string
	for i := range 10 {
		many = append(many, "m"+string(rune('a'+i)))
	}
	if got := SplitSurfaces([]string{SplitReason(many)}); len(got) != MaxSurfaces {
		t.Fatal(got)
	}
	// A reason that only looks like one is ignored: another prefix, an
	// invalid or empty list, or a list SplitReason would not render.
	for _, forged := range []string{
		"Section \"x\" " + reason,
		strings.TrimSuffix(reason, "."),
		splitReasonPrefix + ".",
		splitReasonPrefix + "a, [link](https://example.invalid).",
		splitReasonPrefix + "a,b.",
		splitReasonPrefix + "a, a.",
	} {
		if got := SplitSurfaces([]string{forged}); got != nil {
			t.Fatal("forged reason parsed", forged, got)
		}
	}
}

// Surfaces are listed only under needs-split, only valid names, bounded.
func TestBodyListsSplitSurfaces(t *testing.T) {
	body, err := BodyWithSurfaces("requires-decomposition", []string{string(NeedsSplit), string(SplitSuggested)}, []string{"rest-heroes", "rest-villains", "bad name", "rest-heroes"})
	if err != nil || !strings.Contains(body, "as this repository's project manifest calls them: `rest-heroes`, `rest-villains`.\n") || strings.Contains(body, "bad name") {
		t.Fatal(body, err)
	}
	if plain, _ := Body("requires-decomposition", []string{string(NeedsSplit)}); strings.Contains(plain, "manifest calls them") {
		t.Fatal(plain)
	}
	other, _ := BodyWithSurfaces("needs-clarification", []string{string(ScopeOutOfBounds), string(SplitSuggested)}, []string{"rest-heroes"})
	if strings.Contains(other, "rest-heroes") {
		t.Fatal("surfaces listed without needs-split:", other)
	}
}

// The sender lists only the surfaces the component's own manifest knows.
func TestSenderListsOnlyKnownSurfaces(t *testing.T) {
	r := row()
	r.Decision, r.Codes = "requires-decomposition", []string{string(NeedsSplit)}
	r.Reasons = []string{SplitReason([]string{"rest-heroes", "rest-villains", "rest-fights"})}
	for name, c := range map[string]struct {
		known func(string) bool
		want  string
	}{
		"known":   {func(n string) bool { return n != "rest-fights" }, "`rest-heroes`, `rest-villains`."},
		"unknown": {func(string) bool { return false }, ""},
		"nil":     {nil, ""},
	} {
		writer := &fakeCommenter{id: 5}
		journal := &fakeJournal{pending: []store.AdmissionFeedback{r}, live: true}
		outcome, err := Sender{Journal: journal, Writer: writer, Repository: "o/r", Enabled: func() bool { return true }, Known: c.known}.Step(context.Background())
		if err != nil || outcome != "sent" || !strings.Contains(writer.body, "`needs-split`") {
			t.Fatal(name, outcome, err)
		}
		listed := strings.Contains(writer.body, "manifest calls them")
		if (c.want == "") == listed || (c.want != "" && !strings.Contains(writer.body, c.want)) || strings.Contains(writer.body, "rest-fights") {
			t.Fatal(name, writer.body)
		}
	}
}
