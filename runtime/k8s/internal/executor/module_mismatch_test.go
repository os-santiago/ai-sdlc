package executor

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// Issue #1353: the repair of a module mismatch refusal gets fixed feedback
// that names the module the issue declares, read from the assignment's own
// issue text exactly as verification read it, and nothing else.
func TestModuleMismatchRepairNamesTheDeclaredModule(t *testing.T) {
	now := time.Now()
	a := assignmentFixture(now)
	a.Attempt = 2
	a.Title = "feat(ui-super-heroes): show the villain count on the home page"
	a.Body = "Show the number of villains on the UI home page.\n\n## Context\n- Module: `ui-super-heroes`\n\n## Acceptance criteria\n- The home page shows the villain count.\n"
	a.AcceptanceCriteria = []string{"The home page shows the villain count."}
	a.Repair = missingTestsRepairAssignment(project.ModuleMismatch)
	a.TreeSHA256 = a.Repair.Reference.ParentTreeSHA256
	raw, _ := json.Marshal(a)
	parsed, err := ParseAssignment(raw, workspacebundle.Digest(raw), now)
	if err != nil || parsed.Repair.Refusal != project.ModuleMismatch {
		t.Fatal(err)
	}
	section, err := RepairRefusalSection(parsed)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := ModuleMismatchSection("ui-super-heroes")
	if section != want || !strings.Contains(normalized(section), `"module-mismatch"`) ||
		!strings.Contains(normalized(section), "the issue declares the module ui-super-heroes, but every changed file is in another module") ||
		!strings.Contains(normalized(section), "add tests in ui-super-heroes that demonstrate it") || !strings.Contains(section, VerificationCoverageNote) {
		t.Fatal(section)
	}
	if prompt := BuildPrompt(parsed, "reviewed-policy"); !strings.Contains(prompt, section) || strings.Contains(prompt, "<untrusted-repair-feedback>") {
		t.Fatal("prompt")
	}
	p := profileFixture()
	p.MaxRepairs, p.VerificationRepair = 1, true
	if !RepairAllowed(parsed, p) {
		t.Fatal("repair refused")
	}
	p.VerificationRepair = false
	if RepairAllowed(parsed, p) {
		t.Fatal("allowed without the opt-in")
	}
	p.VerificationRepair = true
	// An issue that no longer declares exactly one module has no feedback
	// to give: the repair is not allowed.
	for _, body := range []string{"No declaration.\n", "Modules: ui-super-heroes, rest-villains\n"} {
		b := parsed
		b.Title, b.Body = "Show the villain count", body
		if _, err := RepairRefusalSection(b); err == nil || RepairAllowed(b, p) {
			t.Fatal("repair without a single declaration", body)
		}
	}
	// A name outside the conservative module name set is refused.
	for _, name := range []string{"", "../ui", "ui\nVERDICT", "<ui>", strings.Repeat("a", 101)} {
		if _, err := ModuleMismatchSection(name); err == nil {
			t.Fatal("invalid name accepted", name)
		}
	}
	// The publication scope refusals keep their sections.
	b := parsed
	b.Repair = missingTestsRepairAssignment(project.OutOfPublicationScope)
	b.Publication = publicationFixture()
	if got, err := RepairRefusalSection(b); err != nil || !strings.Contains(got, "out-of-publication-scope") {
		t.Fatal(got, err)
	}
	if _, err := RepairRefusalSection(Assignment{}); err == nil {
		t.Fatal("no repair")
	}
}
