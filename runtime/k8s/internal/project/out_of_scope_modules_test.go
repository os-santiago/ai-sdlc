package project

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// publication.outOfScopeModules (issue #1353) is optional: absent, the
// canonical form and digest are unchanged; present, it is bound into them
// and round-trips.
func TestOutOfScopeModulesAreOptionalAndBound(t *testing.T) {
	m := generic()
	if strings.Contains(string(m.Canonical()), "outOfScopeModules") {
		t.Fatal("absent outOfScopeModules must stay out of the canonical form")
	}
	m.Publication.OutOfScopeModules = []string{"ui-super-heroes", "services/rest-narration"}
	parsed, err := ParseManifest(m.Canonical())
	if err != nil || parsed.Digest() != m.Digest() || !slices.Equal(parsed.Publication.OutOfScopeModules, m.Publication.OutOfScopeModules) {
		t.Fatal("round trip", err)
	}
	if m.Digest() == generic().Digest() || !strings.Contains(string(m.Canonical()), `"outOfScopeModules":["ui-super-heroes","services/rest-narration"]`) {
		t.Fatal("outOfScopeModules must be bound into the canonical form", string(m.Canonical()))
	}
	// It grants nothing: publication reads allow and deny only.
	if m.Publication.Allows("ui-super-heroes/src/main/webui/app.ts") {
		t.Fatal("an out-of-scope module is never allowed")
	}
}

func TestInvalidOutOfScopeModulesAreRefused(t *testing.T) {
	many := make([]string, MaxOutOfScopeModules+1)
	for i := range many {
		many[i] = fmt.Sprintf("m%d", i)
	}
	for name, modules := range map[string][]string{
		"too many":  many,
		"empty":     {""},
		"root":      {"."},
		"absolute":  {"/ui"},
		"traversal": {"../ui"},
		"git":       {".git"},
		"wildcard":  {"ui-*"},
		"trailing":  {"ui/"},
		"duplicate": {"ui", "ui"},
		"space":     {"ui heroes"},
		"too long":  {strings.Repeat("a", 257)},
	} {
		m := generic()
		m.Publication.OutOfScopeModules = modules
		if m.Validate() == nil {
			t.Errorf("%s accepted", name)
		}
	}
	m := generic()
	m.Publication.OutOfScopeModules = many[:MaxOutOfScopeModules]
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
}
