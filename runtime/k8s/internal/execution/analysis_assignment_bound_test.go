package execution

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
)

// The analysis commands are informative context (issue #1872): an assignment
// that fits MaxAssignmentBytes without them is never refused because of them.
// They are dropped instead, and an assignment that fits keeps them.
func TestEncodeAssignmentDropsAnalysisThatWouldOverflowTheBound(t *testing.T) {
	now := time.Now()
	criteria := make([]string, 8)
	for i := range criteria {
		criteria[i] = strings.Repeat("c", 3600)
	}
	base := func(body string) executor.Assignment {
		return executor.Assignment{Version: executor.AssignmentVersion, WorkItemID: "11111111-1111-4111-8111-111111111111", Attempt: 1,
			Repository: "fixture/product", SourceSHA: strings.Repeat("b", 40), TreeSHA256: strings.Repeat("c", 64), ProfileSHA256: strings.Repeat("d", 64),
			AuthorityRevision: strings.Repeat("e", 64), IssueNumbers: []int{1}, Title: "Bounded fixture", Body: body, AcceptanceCriteria: criteria,
			ExpiresAt: now.Add(time.Minute).UnixMilli()}
	}
	var commands [][]string
	for i := 0; i < 4; i++ {
		command := []string{"go", "vet"}
		for j := 0; j < 30; j++ {
			command = append(command, "./"+strings.Repeat("p", 62))
		}
		commands = append(commands, command)
	}
	large := &executor.Analysis{Commands: commands}

	a := base(strings.Repeat("x", 32*1024-1024))
	plain, _ := json.Marshal(a)
	a.Analysis = large
	with, _ := json.Marshal(a)
	if len(plain) > executor.MaxAssignmentBytes || len(with) <= executor.MaxAssignmentBytes {
		t.Fatalf("fixture sizes %d and %d do not straddle the bound", len(plain), len(with))
	}
	raw, err := encodeAssignment(&a, now)
	if err != nil {
		t.Fatal("an assignment that fits without its analysis was refused:", err)
	}
	if a.Analysis != nil || strings.Contains(string(raw), `"analysis"`) || string(raw) != string(plain) {
		t.Fatal("the overflowing analysis was kept")
	}

	small := base("Synthetic input, not execution authority.")
	small.Analysis = &executor.Analysis{Commands: [][]string{{"ruff", "check", "--no-cache", "."}}, WorkingDir: "app"}
	raw, err = encodeAssignment(&small, now)
	if err != nil || small.Analysis == nil || !strings.Contains(string(raw), `"analysis":{"commands":[["ruff","check","--no-cache","."]],"workingDir":"app"}`) {
		t.Fatalf("an assignment that fits lost its analysis: %v %s", err, raw)
	}

	// An assignment invalid for another reason stays refused.
	bad := base("Synthetic input, not execution authority.")
	bad.Attempt = 0
	bad.Analysis = large
	if _, err = encodeAssignment(&bad, now); err == nil {
		t.Fatal("an invalid assignment was admitted without its analysis")
	}
}
