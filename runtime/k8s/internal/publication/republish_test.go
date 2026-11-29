package publication

import (
	"context"
	"strings"
	"testing"
)

func TestRepublishDigestBindsTheConditionalForwardUpdate(t *testing.T) {
	branch, parent, commit := "ai-sdlc/issue-3-"+strings.Repeat("b", 32), strings.Repeat("d", 40), strings.Repeat("1", 40)
	digest := RepublishDigest(branch, parent, commit)
	if digest == "" || digest == RepublishDigest(branch, commit, parent) || digest == RepublishDigest("ai-sdlc/issue-3-"+strings.Repeat("c", 32), parent, commit) {
		t.Fatal("digest does not bind branch, parent and commit")
	}
	for name, args := range map[string][3]string{
		"same commit":  {branch, parent, parent},
		"other branch": {"main", parent, commit},
		"short parent": {branch, "d", commit},
		"bad commit":   {branch, parent, strings.Repeat("G", 40)},
	} {
		if RepublishDigest(args[0], args[1], args[2]) != "" {
			t.Fatal("invalid republish accepted", name)
		}
		if _, e := ExpectRepublish("os-santiago/homedir", args[0], args[1], args[2]); e == nil {
			t.Fatal("invalid expectation accepted", name)
		}
	}
	x, e := ExpectRepublish("os-santiago/homedir", branch, parent, commit)
	if e != nil || x.Kind != EffectRepublish || x.Source != parent || x.SHA != commit || x.Branch != branch || x.RequestDigest != digest {
		t.Fatal("expectation", x, e)
	}
}

// The branch at the repaired commit is the fast-forward; still at its
// parent it is absent; anywhere else, or missing, it is different.
func TestReaderObservesARepublish(t *testing.T) {
	branch, parent, commit := "ai-sdlc/issue-3-"+strings.Repeat("b", 32), strings.Repeat("d", 40), strings.Repeat("1", 40)
	x, e := ExpectRepublish("os-santiago/homedir", branch, parent, commit)
	if e != nil {
		t.Fatal(e)
	}
	ref := func(sha string) map[string]any {
		return map[string]any{"ref": "refs/heads/" + branch, "object": map[string]string{"type": "commit", "sha": sha}}
	}
	path := "/git/ref/heads/" + branch
	for name, c := range map[string]struct {
		objects map[string]any
		want    string
	}{
		"exact":     {map[string]any{path: ref(commit)}, ObservedExact},
		"at-parent": {map[string]any{path: ref(parent)}, ObservedAbsent},
		"elsewhere": {map[string]any{path: ref(strings.Repeat("7", 40))}, ObservedDifferent},
		"missing":   {map[string]any{}, ObservedDifferent},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeForge{objects: c.objects}
			got, e := readerFixture(t, f).Observe(context.Background(), x)
			if e != nil || got.State != c.want || f.writes.Load() != 0 {
				t.Fatal(got, e)
			}
		})
	}
	f := &fakeForge{objects: map[string]any{path: ref(commit)}, controlMissing: true}
	if got, e := readerFixture(t, f).Observe(context.Background(), x); e == nil {
		t.Fatal("observation trusted without the parent commit", got)
	}
}
