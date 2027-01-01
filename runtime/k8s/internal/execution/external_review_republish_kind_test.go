package execution

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergegate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/merging"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

func TestOrdinaryPublicationCannotRepublish(t *testing.T) {
	_, db, r := publicationJournalFixture(t)
	ctx := context.Background()
	c := publicationClaim(t, db, r)
	for _, kind := range []string{"tree", "commit"} {
		effect, e := db.BeginPublicationEffect(ctx, c, kind, authority.Digest([]byte(kind)))
		if e != nil || db.AcknowledgePublicationEffect(ctx, effect, publicationReceipt(kind)) != nil {
			t.Fatal(kind, e)
		}
	}
	if _, e := db.BeginPublicationEffect(ctx, c, "republish", authority.Digest([]byte("republish"))); e == nil {
		t.Fatal("an ordinary publication fast-forwarded a branch")
	}
}

// The merge journal accepts a merge request only for the head the pushed
// external review chain ends at: once a round is pushed, the published head
// is refused, and the pushed head (with its tree and the recorded lineage,
// the published head) is accepted (issue #1505).
func TestMergeJournalAcceptsOnlyThePushedChainHead(t *testing.T) {
	f, db, r, cmd := mergeJournalFixture(t)
	ctx := context.Background()
	now := time.Now()
	l := externalreview.Lineage{Version: externalreview.LineageVersion, PublicationID: cmd.PublicationID, ParentCandidateID: "execution-" + strings.Repeat("2", 64),
		Round: 1, BaseSHA: cmd.BaseSHA, ParentHeadSHA: cmd.HeadSHA, FeedbackSHA256: strings.Repeat("e", 64), StartedAt: now.UnixMilli(), DeadlineAt: now.Add(time.Hour).UnixMilli()}
	lineage, _ := json.Marshal(l)
	tx, e := f.Admin.Pool.Begin()
	if e != nil {
		t.Fatal(e)
	}
	if _, e = tx.Exec(`SET LOCAL session_replication_role = replica`); e != nil {
		t.Fatal(e)
	}
	head, tree := strings.Repeat("d", 40), strings.Repeat("e", 40)
	if _, e = tx.Exec(`INSERT INTO external_review_rounds(id,publication_id,round,lineage,lineage_sha256,items,feedback_sha256,deadline_at,state,result_head,result_tree,handoff_id,republication_id,finished_at)
 VALUES($1,$2,1,$3,$4,'[]',$5,$6,'pushed',$7,$8,'external-repair-command-'||repeat('1',64),'publication-'||repeat('9',64),clock_timestamp())`, l.ID(), cmd.PublicationID, lineage, authority.Digest(lineage), l.FeedbackSHA256, time.UnixMilli(l.DeadlineAt), head, tree); e != nil {
		t.Fatal(e)
	}
	if e = tx.Commit(); e != nil {
		t.Fatal(e)
	}
	InsertRepublicationForTest(t, f.Admin, l.ID(), "execution-"+strings.Repeat("9", 64), "execution-"+strings.Repeat("2", 64), "published", '9')
	if db.QueueMerge(ctx, r) == nil {
		t.Fatal("the published head was merged after a pushed round")
	}
	for _, change := range []func(*merging.Command){
		func(c *merging.Command) { c.HeadSHA = head },                                     // the published tree with the pushed head
		func(c *merging.Command) { c.TreeSHA = tree },                                     // the pushed tree with the published head
		func(c *merging.Command) { c.HeadSHA, c.TreeSHA = strings.Repeat("7", 40), tree }, // another head
		// The pushed head without its recorded lineage (a parent on the
		// base), or with a lineage the chain never recorded.
		func(c *merging.Command) { c.HeadSHA, c.TreeSHA = head, tree },
		func(c *merging.Command) { c.HeadSHA, c.TreeSHA, c.Lineage = head, tree, strings.Repeat("7", 40) },
		func(c *merging.Command) {
			c.HeadSHA, c.TreeSHA, c.Lineage = head, tree, mergegate.LineageOf([]string{strings.Repeat("7", 40), cmd.HeadSHA})
		},
		// The published head with a lineage.
		func(c *merging.Command) { c.Lineage = strings.Repeat("7", 40) },
	} {
		changed := cmd
		change(&changed)
		if db.QueueMerge(ctx, chainMergeRequest(t, f, r, changed)) == nil {
			t.Fatal("a head outside the chain was accepted", changed.HeadSHA, changed.TreeSHA)
		}
	}
	chained := cmd
	chained.HeadSHA, chained.TreeSHA, chained.Lineage = head, tree, cmd.HeadSHA
	if e = db.QueueMerge(ctx, chainMergeRequest(t, f, r, chained)); e != nil {
		t.Fatal("the pushed chain head was refused", e)
	}
}

func chainMergeRequest(t *testing.T, f *lifecycleFixture, r store.MergeRequest, c merging.Command) store.MergeRequest {
	t.Helper()
	var gate mergegate.Observation
	if json.Unmarshal(r.Gate, &gate) != nil {
		t.Fatal("gate fixture")
	}
	gate.Expected = c.Expected()
	raw, _ := json.Marshal(gate)
	c.GateSHA256 = authority.Digest(raw)
	return signedMergeRequest(t, f, r, c, raw)
}
