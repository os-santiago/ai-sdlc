package executor

import (
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// verdictReask is an optional reviewer-profile setting: omitted keeps the
// original fail-closed policy, present it is exactly true, and a generation
// profile never carries it.
func TestVerdictReaskIsAReviewerOnlyOptIn(t *testing.T) {
	review := func(mutate func(map[string]any)) []byte {
		return profileRaw(t, func(d map[string]any) {
			d["version"], d["maxSeconds"] = ReviewProfileVersion, 180
			mutate(d)
		})
	}
	raw := review(func(map[string]any) {})
	if p, err := ParseReviewProfile(raw, workspacebundle.Digest(raw)); err != nil || p.VerdictReask {
		t.Fatal("default reviewer profile", p, err)
	}
	raw = review(func(d map[string]any) { d["verdictReask"] = true })
	if p, err := ParseReviewProfile(raw, workspacebundle.Digest(raw)); err != nil || !p.VerdictReask {
		t.Fatal("opted-in reviewer profile", p, err)
	}
	for _, bad := range []any{false, nil, "true", 1} {
		raw = review(func(d map[string]any) { d["verdictReask"] = bad })
		if _, err := ParseReviewProfile(raw, workspacebundle.Digest(raw)); err == nil {
			t.Fatal("accepted verdictReask", bad)
		}
	}
	raw = profileRaw(t, func(d map[string]any) { d["verdictReask"] = true })
	if _, err := ParseProfile(raw, workspacebundle.Digest(raw)); err == nil {
		t.Fatal("generation profile accepted verdictReask")
	}
}
