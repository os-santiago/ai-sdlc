package publicationflow

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/publication"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

type srcScope struct{}

func (srcScope) Allows(path string) bool  { return strings.HasPrefix(path, "src/") }
func (srcScope) Harness(path string) bool { return strings.HasPrefix(path, "src/test/resources/") }

// Code, not the prompt, decides which files a republish may change relative
// to its start candidate: a path outside the publication scope, on the
// harness, or no change at all is refused.
func TestRepublishDeltaEnforcesTheScope(t *testing.T) {
	file := func(text string) *workspacebundle.File { return &workspacebundle.File{Mode: 0644, Data: []byte(text)} }
	start := candidate.Delta{SourceSHA: strings.Repeat("a", 40), Changes: []candidate.Change{{Path: "src/A.java", After: file("one")}}}
	with := func(changes ...candidate.Change) candidate.Delta {
		d := start
		d.Changes = append(append([]candidate.Change{}, start.Changes...), changes...)
		return d
	}
	if e := republishDelta(srcScope{}, start, with(candidate.Change{Path: "src/B.java", After: file("two")})); e != nil {
		t.Fatal("in-scope repair refused", e)
	}
	for name, after := range map[string]candidate.Delta{
		"outside the scope": with(candidate.Change{Path: ".github/workflows/x.yml", After: file("x")}),
		"on the harness":    with(candidate.Change{Path: "src/test/resources/fixture.json", After: file("x")}),
		"unchanged":         start,
	} {
		if republishDelta(srcScope{}, start, after) == nil {
			t.Error("accepted", name)
		}
	}
}

// The commit a publication creates has one parent: the source for a new
// pull request, the round's parent head for an external review repair.
func TestCommitParent(t *testing.T) {
	c := publication.Command{SourceSHA: strings.Repeat("a", 40)}
	if publication.CommitParent(c) != c.SourceSHA {
		t.Fatal("new pull request parent")
	}
	c.ExternalReview = &externalreview.Reference{ParentHeadSHA: strings.Repeat("d", 40)}
	if publication.CommitParent(c) != strings.Repeat("d", 40) {
		t.Fatal("republished commit parent")
	}
}

// Before each republish effect the round is re-read: a read failure, or any
// change of round, publication, start, branch, pull request, parent head or
// deadline, stops the effect.
func TestRoundUnchangedRefusesAnyChange(t *testing.T) {
	target := store.ExternalRepublishTarget{RoundID: "external-repair-" + strings.Repeat("a", 64), PublicationID: "publication-" + strings.Repeat("b", 64), Round: 1,
		StartCandidateID: "execution-" + strings.Repeat("c", 64), Branch: "ai-sdlc/issue-3-" + strings.Repeat("b", 32), PullRequest: 17, ParentHeadSHA: strings.Repeat("d", 40),
		DeadlineAt: time.UnixMilli(1_900_000_000_000)}
	read := func(t store.ExternalRepublishTarget, e error) func(context.Context) (store.ExternalRepublishTarget, error) {
		return func(context.Context) (store.ExternalRepublishTarget, error) { return t, e }
	}
	if e := roundUnchanged(context.Background(), read(target, nil), target); e != nil {
		t.Fatal("unchanged round refused", e)
	}
	if roundUnchanged(context.Background(), read(target, errors.New("round expired")), target) == nil {
		t.Fatal("a failed re-read passed")
	}
	for name, change := range map[string]func(*store.ExternalRepublishTarget){
		"round":       func(x *store.ExternalRepublishTarget) { x.RoundID = "external-repair-" + strings.Repeat("e", 64) },
		"publication": func(x *store.ExternalRepublishTarget) { x.PublicationID = "publication-" + strings.Repeat("e", 64) },
		"number":      func(x *store.ExternalRepublishTarget) { x.Round = 2 },
		"start":       func(x *store.ExternalRepublishTarget) { x.StartCandidateID = "execution-" + strings.Repeat("e", 64) },
		"branch":      func(x *store.ExternalRepublishTarget) { x.Branch = "ai-sdlc/issue-4-" + strings.Repeat("b", 32) },
		"pull":        func(x *store.ExternalRepublishTarget) { x.PullRequest = 18 },
		"parent":      func(x *store.ExternalRepublishTarget) { x.ParentHeadSHA = strings.Repeat("e", 40) },
		"deadline":    func(x *store.ExternalRepublishTarget) { x.DeadlineAt = x.DeadlineAt.Add(time.Second) },
	} {
		latest := target
		change(&latest)
		if roundUnchanged(context.Background(), read(latest, nil), target) == nil {
			t.Error("changed round passed", name)
		}
	}
}
