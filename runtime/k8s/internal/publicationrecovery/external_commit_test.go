package publicationrecovery

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/publication"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/verification"
)

// A republished commit's only parent is the pull request head it
// fast-forwards (the round's ParentHeadSHA), never the command's source:
// reconciliation re-derives the journaled commit request with that parent,
// and refuses one journaled with the source as parent.
func TestReconcileExternalCommitParent(t *testing.T) {
	head, source := strings.Repeat("d", 40), strings.Repeat("a", 40)
	cmd := publication.Command{Version: publication.Version, CandidateID: "execution-" + strings.Repeat("5", 64), WorkItemID: "w", Repository: "os-santiago/homedir",
		IssueNumber: 3, SourceSHA: source, ExpiresAt: 1,
		ExternalReview: &externalreview.Reference{RoundID: "external-repair-" + strings.Repeat("1", 64), PublicationID: "publication-" + strings.Repeat("2", 64), Round: 1,
			StartCandidateID: "execution-" + strings.Repeat("3", 64), ParentHeadSHA: head, BaseSHA: source, FeedbackSHA256: strings.Repeat("4", 64),
			StartTreeSHA256: strings.Repeat("6", 64), OriginalTreeSHA256: strings.Repeat("7", 64), DeadlineAt: 1}}
	plan := publication.TreePlan{Repository: cmd.Repository, Request: publication.TreeRequest{BaseTree: strings.Repeat("a", 40), Tree: []publication.TreeEntry{
		{Path: verification.LocaleSource, Mode: "100644", Type: "blob", Content: "source"}, {Path: verification.LocaleNewTest, Mode: "100644", Type: "blob", Content: "test"}}},
		ExpectedTreeSHA: strings.Repeat("b", 40), Branch: publication.BranchName(cmd), CommitMessage: publication.CommitMessage(cmd.IssueNumber), CommitIdentity: project.DefaultCommitIdentity}
	commitTime := time.Unix(time.Now().Unix(), 0)
	payload, _ := json.Marshal(cmd)
	r := &Reconciler{Plan: func(context.Context, publication.Command) (publication.TreePlan, error) { return plan, nil }}
	journal := func(parent string) store.PublicationReconciliation {
		x, e := publication.ExpectCommit(plan, parent, commitTime)
		if e != nil {
			t.Fatal(e)
		}
		return store.PublicationReconciliation{RequestID: cmd.ID(), Repository: cmd.Repository, PayloadDigest: authority.Digest(payload), Payload: payload,
			PlanDigest: publication.PlanDigest(cmd, plan), CommitTime: commitTime, Kind: publication.EffectCommit, RequestDigest: x.RequestDigest,
			Completed: []store.PublicationEvidence{{Kind: "tree", Receipt: store.PublicationReceipt{Kind: "tree", SHA: plan.ExpectedTreeSHA}}}, Consistent: true}
	}
	want, _ := publication.ExpectCommit(plan, head, commitTime)
	if x, outcome := r.expect(context.Background(), journal(head)); outcome != "" || x.SHA != want.SHA || x.Source != head {
		t.Fatal("the republished commit was not re-derived on the pull request head", outcome, x.Source)
	}
	if _, outcome := r.expect(context.Background(), journal(source)); outcome != Unplanned {
		t.Fatal("a republished commit on the source was re-derived", outcome)
	}
}
