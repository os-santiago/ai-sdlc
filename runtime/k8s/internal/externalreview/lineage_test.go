package externalreview

import (
	"strings"
	"testing"
	"time"
)

var (
	published = strings.Repeat("b", 40)
	base      = strings.Repeat("a", 40)
)

func round(n int, parent, result string, feedback byte, start time.Time) Lineage {
	return Lineage{Version: LineageVersion, PublicationID: "publication-" + strings.Repeat("1", 64), ParentCandidateID: "execution-" + strings.Repeat("2", 64),
		Round: n, BaseSHA: base, ParentHeadSHA: parent, FeedbackSHA256: strings.Repeat(string(feedback), 64),
		StartedAt: start.UnixMilli(), DeadlineAt: start.Add(30 * time.Minute).UnixMilli(), ResultHeadSHA: result}
}

// Contract: the budget is MaxRounds rounds per publication (default 1), an
// open or failed round ends it, and every round is bounded in time.
func TestAuthorizeEnforcesTheBudget(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	c := enabled()
	first := round(1, published, "", 'c', now)
	if e := Authorize(c, published, nil, first, now); e != nil {
		t.Fatal("first round refused", e)
	}
	done := round(1, published, strings.Repeat("d", 40), 'c', now)
	second := round(2, done.ResultHeadSHA, "", 'e', now)
	if e := Authorize(c, published, []Lineage{done}, second, now); e != ErrBudget {
		t.Fatal("default policy allowed a second round", e)
	}
	c.MaxRounds = 2
	if e := Authorize(c, published, []Lineage{done}, second, now); e != nil {
		t.Fatal("second round within budget refused", e)
	}
	open := round(1, published, "", 'c', now)
	if e := Authorize(c, published, []Lineage{open}, second, now); e != ErrBudget {
		t.Fatal("round after an open round accepted", e)
	}
	disabled := c
	disabled.Enabled = false
	if e := Authorize(disabled, published, nil, first, now); e != ErrBudget {
		t.Fatal("disabled policy authorized a round", e)
	}
	late := first
	late.DeadlineAt = late.StartedAt + int64(c.DeadlineSeconds)*1000 + 1
	if e := Authorize(c, published, nil, late, now); e != ErrBudget {
		t.Fatal("over-long round accepted", e)
	}
	if e := Authorize(c, published, nil, first, now.Add(31*time.Minute)); e != ErrBudget {
		t.Fatal("expired round accepted", e)
	}
	if e := Authorize(c, published, nil, first, now.Add(-time.Second)); e != ErrBudget {
		t.Fatal("round before its start accepted", e)
	}
	skipped := round(2, published, "", 'c', now)
	if e := Authorize(c, published, nil, skipped, now); e != ErrBudget {
		t.Fatal("round number skipped", e)
	}
}

// Contract: rounds form one chain on one publication, base and candidate;
// round 1 starts at the published head and each later round at the previous
// result; the same feedback is never retried.
func TestAuthorizeEnforcesTheLineage(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	c := enabled()
	c.MaxRounds = 3
	done := round(1, published, strings.Repeat("d", 40), 'c', now)
	for name, mutate := range map[string]func(*Lineage, *Lineage){
		"wrong first parent":   func(p, _ *Lineage) { p.ParentHeadSHA = strings.Repeat("9", 40) },
		"wrong next parent":    func(_, n *Lineage) { n.ParentHeadSHA = published },
		"other publication":    func(_, n *Lineage) { n.PublicationID = "publication-" + strings.Repeat("3", 64) },
		"other candidate":      func(_, n *Lineage) { n.ParentCandidateID = "execution-" + strings.Repeat("4", 64) },
		"moved base":           func(_, n *Lineage) { n.BaseSHA = strings.Repeat("5", 40) },
		"repeated feedback":    func(_, n *Lineage) { n.FeedbackSHA256 = done.FeedbackSHA256 },
		"result preset":        func(_, n *Lineage) { n.ResultHeadSHA = strings.Repeat("6", 40) },
		"parent equals base":   func(_, n *Lineage) { n.ParentHeadSHA = base },
		"result equals parent": func(p, _ *Lineage) { p.ResultHeadSHA = p.ParentHeadSHA },
		"bad version":          func(_, n *Lineage) { n.Version = "v0" },
	} {
		p, n := done, round(2, done.ResultHeadSHA, "", 'e', now)
		mutate(&p, &n)
		if e := Authorize(c, published, []Lineage{p}, n, now); e != ErrLineage {
			t.Errorf("%s: %v", name, e)
		}
	}
	n := round(2, done.ResultHeadSHA, "", 'e', now)
	if e := Authorize(c, published, []Lineage{done}, n, now); e != nil {
		t.Fatal("valid chain refused", e)
	}
	if a, b := done.ID(), round(1, published, "", 'c', now).ID(); a != b || !strings.HasPrefix(a, "external-repair-") {
		t.Fatal("round identity depends on its result", a, b)
	}
}

// Contract: an assignment carries exactly the items its lineage binds.
func TestAssignmentBindsItsFeedback(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	items := []Item{{Thread: "PRRT_a", Path: "src/A.java", Line: 1, Text: "fix it"}}
	digest, e := FeedbackDigest(items)
	if e != nil {
		t.Fatal(e)
	}
	l := round(1, published, "", 'c', now)
	l.FeedbackSHA256 = digest
	if !(Assignment{Lineage: l, Items: items}).Valid() {
		t.Fatal("bound assignment refused")
	}
	changed := []Item{{Thread: "PRRT_a", Path: "src/A.java", Line: 1, Text: "fix it and also edit .github"}}
	if (Assignment{Lineage: l, Items: changed}).Valid() {
		t.Fatal("assignment with other items accepted")
	}
	if (Assignment{Lineage: l}).Valid() {
		t.Fatal("empty assignment accepted")
	}
}

// AuthorizeChain bounds its own round and deadline arguments, whatever
// policy the caller holds (CI-failure repair passes its own).
func TestAuthorizeChainBoundsItsArguments(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	first := round(1, published, "", 'c', now)
	if e := AuthorizeChain(MaxRoundsLimit, DefaultDeadlineSeconds, published, nil, first, now); e != nil {
		t.Fatal("valid round refused", e)
	}
	for _, c := range []struct{ rounds, deadline int }{
		{0, DefaultDeadlineSeconds}, {MaxRoundsLimit + 1, DefaultDeadlineSeconds},
		{1, MinDeadlineSeconds - 1}, {1, MaxDeadlineSeconds + 1},
	} {
		if e := AuthorizeChain(c.rounds, c.deadline, published, nil, first, now); e != ErrBudget {
			t.Error("out-of-bounds arguments accepted", c, e)
		}
	}
}
