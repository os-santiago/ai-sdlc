package executor

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repair"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

func publicationFixture() *Publication {
	return &Publication{Allow: []string{"src/main/java/**", "src/test/java/**", "templates/**"}, Deny: []string{"**/*.sql"},
		MaxChangedFiles: 12, MaxChangedBytes: 65536, MaxFileBytes: 32768}
}

// normalized joins the prompt's wrapped lines, so a phrase can be found
// whatever line it breaks across.
func normalized(s string) string { return strings.Join(strings.Fields(s), " ") }

// Issue #982: the generator prompt states the reviewed manifest's publication
// scope (allowed and denied patterns, with the always-denied automation, and
// the size limits), and an assignment without one keeps its prompt.
func TestPromptStatesThePublicationScope(t *testing.T) {
	now := time.Now()
	a := assignmentFixture(now)
	without := BuildPrompt(a, "reviewed-policy")
	if strings.Contains(without, "Publication scope") || strings.Contains(without, "allowed paths") {
		t.Fatal("an assignment without a scope states one")
	}
	a.Publication = publicationFixture()
	raw, _ := json.Marshal(a)
	parsed, err := ParseAssignment(raw, workspacebundle.Digest(raw), now)
	if err != nil || parsed.Publication == nil {
		t.Fatal("assignment with a scope refused", err)
	}
	prompt := BuildPrompt(parsed, "reviewed-policy")
	scope := prompt[:strings.Index(prompt, "<untrusted-issue-data>")]
	text := normalized(scope)
	for _, phrase := range []string{
		"allowed paths: src/main/java/** src/test/java/** templates/**",
		"denied paths (they win over allowed ones): **/*.sql " + strings.Join(project.AlwaysDenied(), " "),
		"at most 12 changed files, each at most 32768 bytes, and at most 65536 bytes in total",
		"no deleted files, mode changes or binary files",
		"refuses the whole candidate otherwise",
		"never change, add or delete a file outside it",
		"such as an API document, that no allowed pattern matches",
	} {
		if !strings.Contains(text, phrase) {
			t.Fatal("prompt lacks", phrase, "\n", scope)
		}
	}
	// The scope is reviewed policy, stated before the untrusted issue data.
	if strings.Index(prompt, "Publication scope:") > strings.Index(prompt, "<untrusted-issue-data>") {
		t.Fatal("scope inside or after the issue data")
	}
	// The stated file bound is the writer's when the manifest's is larger.
	large := *publicationFixture()
	large.MaxChangedBytes, large.MaxFileBytes = 4<<20, 2<<20
	if !strings.Contains(normalized(publicationGuidance(&large)), "each at most 524288 bytes") {
		t.Fatal("writer bound not stated")
	}
	for name, mutate := range map[string]func(*Publication){
		"no allow":       func(p *Publication) { p.Allow = nil },
		"unsafe pattern": func(p *Publication) { p.Allow = []string{"src/<tag>"} },
		"spaced pattern": func(p *Publication) { p.Deny = []string{"a b"} },
		"no file limit":  func(p *Publication) { p.MaxChangedFiles = 0 },
		"file over total": func(p *Publication) {
			p.MaxFileBytes = p.MaxChangedBytes + 1
		},
	} {
		b := a
		b.Publication = publicationFixture()
		mutate(b.Publication)
		raw, _ := json.Marshal(b)
		if _, err := ParseAssignment(raw, workspacebundle.Digest(raw), now); err == nil {
			t.Fatal("accepted", name)
		}
	}
}

// A publication scope verification repair carries only its reason; its
// prompt holds the fixed feedback the reason selects followed by the
// manifest's scope, and nothing derived from the candidate.
func TestPublicationScopeRepairGetsFixedFeedbackAndTheManifestScope(t *testing.T) {
	now := time.Now()
	for _, reason := range repair.PublicationScopeRefusals {
		a := assignmentFixture(now)
		a.Attempt = 2
		a.Repair = missingTestsRepairAssignment(reason)
		a.TreeSHA256 = a.Repair.Reference.ParentTreeSHA256
		a.Publication = publicationFixture()
		raw, _ := json.Marshal(a)
		parsed, err := ParseAssignment(raw, workspacebundle.Digest(raw), now)
		if err != nil || parsed.Repair.Refusal != reason {
			t.Fatal(reason, err)
		}
		prompt := BuildPrompt(parsed, "reviewed-policy")
		section, err := RefusalSection(reason, parsed.Publication)
		if err != nil || !strings.HasSuffix(prompt, section) || !strings.Contains(section, PublicationScopeFeedback[reason]) {
			t.Fatal("fixed feedback", reason, prompt)
		}
		text := normalized(section)
		for _, phrase := range []string{`("` + reason + `")`, "before running it", "allowed paths: src/main/java/** src/test/java/** templates/**",
			"at most 12 changed files", "Never weaken, skip or delete an existing test", "This is the only repair"} {
			if !strings.Contains(text, phrase) {
				t.Fatal("section lacks", reason, phrase)
			}
		}
		if strings.Contains(prompt, VerificationFailureTag) || strings.Contains(prompt, "untrusted-repair-feedback") ||
			strings.Contains(prompt, a.Repair.Reference.FailureSHA256) || strings.Contains(prompt, a.Repair.Reference.VerificationID) {
			t.Fatal("scope repair prompt carries more than its fixed feedback", reason)
		}
		if _, err := RefusalSection(reason, nil); err == nil {
			t.Fatal("scope feedback without the manifest scope", reason)
		}
	}
	if _, err := RefusalSection("test-deleted", publicationFixture()); err == nil {
		t.Fatal("fixed feedback for another reason")
	}
	// A missing-tests repair keeps its section byte for byte.
	for _, reason := range repair.MissingTestsRefusals {
		want, _ := MissingTestsSection(reason)
		if got, err := RefusalSection(reason, publicationFixture()); err != nil || got != want {
			t.Fatal("missing-tests section changed", reason)
		}
	}
}

// The workload compiler admits a publication scope repair only with the
// verification repair opt-in and the manifest scope to state.
func TestRepairAllowedGuardsPublicationScopeRepairs(t *testing.T) {
	p := profileFixture()
	p.MaxRepairs = 1
	p.VerificationRepair = true
	for _, reason := range repair.PublicationScopeRefusals {
		a := Assignment{Attempt: 2, Repair: missingTestsRepairAssignment(reason)}
		if RepairAllowed(a, p) {
			t.Fatal("allowed without the scope", reason)
		}
		a.Publication = publicationFixture()
		if !RepairAllowed(a, p) {
			t.Fatal("refused with the scope", reason)
		}
		p.VerificationRepair = false
		if RepairAllowed(a, p) {
			t.Fatal("allowed without the opt-in", reason)
		}
		p.VerificationRepair = true
	}
}
