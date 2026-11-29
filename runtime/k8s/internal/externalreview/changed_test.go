package externalreview

import (
	"slices"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

func TestChangedPathsComparesCumulativeDeltas(t *testing.T) {
	file := func(text string) *workspacebundle.File { return &workspacebundle.File{Mode: 0644, Data: []byte(text)} }
	base := candidate.Delta{SourceSHA: strings.Repeat("a", 40), SourceTreeSHA256: strings.Repeat("b", 64)}
	start, result := base, base
	start.Changes = []candidate.Change{
		{Path: "src/kept.java", After: file("same")},
		{Path: "src/edited.java", After: file("old")},
		{Path: "src/reverted.java", After: file("changed")},
		{Path: "src/deleted.java", After: nil},
	}
	result.Changes = []candidate.Change{
		{Path: "src/kept.java", After: file("same")},
		{Path: "src/edited.java", After: file("new")},
		{Path: "src/deleted.java", After: file("restored")},
		{Path: "src/added.java", After: file("added")},
	}
	got, e := ChangedPaths(start, result)
	want := []string{"src/added.java", "src/deleted.java", "src/edited.java", "src/reverted.java"}
	if e != nil || !slices.Equal(got, want) {
		t.Fatal(got, e)
	}
	mode := result
	mode.Changes = []candidate.Change{{Path: "src/kept.java", After: &workspacebundle.File{Mode: 0755, Data: []byte("same")}}}
	if got, e := ChangedPaths(start, mode); e != nil || !slices.Contains(got, "src/kept.java") {
		t.Fatal("a mode change was not a change", got, e)
	}
	other := result
	other.SourceTreeSHA256 = strings.Repeat("c", 64)
	if _, e := ChangedPaths(start, other); e == nil {
		t.Fatal("deltas of different sources compared")
	}
	twice := result
	twice.Changes = append(twice.Changes, candidate.Change{Path: "src/added.java", After: file("again")})
	if _, e := ChangedPaths(start, twice); e == nil {
		t.Fatal("a delta naming a path twice was accepted")
	}
}
