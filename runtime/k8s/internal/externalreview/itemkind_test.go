package externalreview

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// The item-kind discriminator (issue #964, stage 2): a round's items are
// all forge review threads ("review") or all CI-failure check evidence
// ("check"), never a mix and never another shape.
func TestItemsKindDiscriminatesTheRound(t *testing.T) {
	check := Item{Thread: "CHECK_" + strings.Repeat("ab", 12), Text: `Required check "build" concluded "failure".`}
	for name, c := range map[string]struct {
		items []Item
		kind  string
	}{
		"review":       {[]Item{{Thread: "PRRT_a", Text: "x"}}, "review"},
		"check":        {[]Item{check}, "check"},
		"two checks":   {[]Item{check, {Thread: "CHECK_" + strings.Repeat("cd", 12), Text: "y"}}, "check"},
		"mixed":        {[]Item{check, {Thread: "PRRT_a", Text: "x"}}, ""},
		"empty":        {nil, ""},
		"not an ID":    {[]Item{{Thread: "CHECK_xyz", Text: "x"}}, ""},
		"uppercase id": {[]Item{{Thread: "CHECK_" + strings.Repeat("AB", 12), Text: "x"}}, ""},
	} {
		if kind := ItemsKind(c.items); kind != c.kind {
			t.Errorf("%s: %q", name, kind)
		}
	}
}

// An assignment binds check-failure items exactly as it binds review items;
// a mix of kinds is not a round.
func TestAssignmentBindsCheckItems(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	items := []Item{{Thread: "CHECK_" + strings.Repeat("ab", 12), Text: `Required check "build" concluded "failure" on the pull request head.`}}
	digest, e := FeedbackDigest(items)
	if e != nil {
		t.Fatal(e)
	}
	l := round(1, published, "", 'c', now)
	l.FeedbackSHA256 = digest
	if !(Assignment{Lineage: l, Items: items}).Valid() {
		t.Fatal("check assignment refused")
	}
	mixed := append(slices.Clone(items), Item{Thread: "PRRT_a", Text: "finding"})
	raw, _ := FeedbackDigest(mixed)
	l.FeedbackSHA256 = raw
	if (Assignment{Lineage: l, Items: mixed}).Valid() {
		t.Fatal("a mixed-kind assignment accepted")
	}
}

// Declaration, per-item verdicts and the review proof's item section name
// check items by their CHECK_ IDs exactly as review threads by PRRT_ IDs.
func TestCheckItemsDeclareAndJudge(t *testing.T) {
	items := []Item{
		{Thread: "CHECK_" + strings.Repeat("ab", 12), Text: "check build failed"},
		{Thread: "CHECK_" + strings.Repeat("cd", 12), Text: "check lint failed"},
	}
	ids, e := ParseDeclaration([]byte(`{"addressed":["`+items[1].Thread+`"]}`), items)
	if e != nil || !slices.Equal(ids, []string{items[1].Thread}) {
		t.Fatal("check declaration", ids, e)
	}
	if _, e = ParseDeclaration([]byte(`{"addressed":["CHECK_`+strings.Repeat("ab", 12)+` "]}`), items); e == nil {
		t.Fatal("malformed check ID declared")
	}
	message := "Reviewed the fix.\nITEM " + items[0].Thread + ": addressed\nITEM " + items[1].Thread + ": not_addressed\nVERDICT: approve"
	approved, e := ParseItemVerdicts(message, []string{items[0].Thread, items[1].Thread})
	if e != nil || !slices.Equal(approved, []string{items[0].Thread}) {
		t.Fatal("check verdicts", approved, e)
	}
	digest, e := FeedbackDigest(items)
	if e != nil {
		t.Fatal(e)
	}
	r := ItemReview{FeedbackSHA256: digest, Addressed: []string{items[0].Thread, items[1].Thread}, Approved: []string{items[0].Thread}}
	if !r.Shape() || !r.Binds(items) {
		t.Fatal("check item review refused")
	}
}

// The fences name check evidence as such and keep the fixed instructions.
func TestCheckFenceNamesTheEvidence(t *testing.T) {
	items := []Item{{Thread: "CHECK_" + strings.Repeat("ab", 12), Text: `Required check "build" concluded "failure".`}}
	prompt, e := Fence(items)
	if e != nil || !strings.Contains(prompt, "required checks concluded failed") || !strings.Contains(prompt, DeclarationPath) {
		t.Fatal("check fence", e)
	}
	digest, _ := FeedbackDigest(items)
	review, e := ReviewFence(ReviewItems{Items: items, Addressed: []string{items[0].Thread}})
	if e != nil || !strings.Contains(review, "failed required checks") || digest == "" {
		t.Fatal("check review fence", e)
	}
	if strings.Contains(prompt, "third-party reviewer") || strings.Contains(review, "third-party review threads") {
		t.Fatal("check evidence named as review threads")
	}
}
