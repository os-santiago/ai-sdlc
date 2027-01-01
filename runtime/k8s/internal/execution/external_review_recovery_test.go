package execution_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/execution"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/publication"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/publicationrecovery"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// republishJournal claims republication id and journals tree and commit
// (acknowledged) and the republish: acknowledged when ack, otherwise begun
// only. It returns the claim.
func republishJournal(t *testing.T, f execution.PublishedMergeTestFixture, id string, ack bool) store.PublicationClaim {
	t.Helper()
	ctx := context.Background()
	claim, e := f.DB.ClaimPublication(ctx, id, strings.Repeat("f", 64))
	if e != nil {
		t.Fatal(e)
	}
	for _, kind := range []string{"tree", "commit", "republish"} {
		effect, e := f.DB.BeginPublicationEffect(ctx, claim, kind, authority.Digest([]byte(kind)))
		if e != nil {
			t.Fatal(kind, e)
		}
		if kind == "republish" && !ack {
			break
		}
		receipt := store.PublicationReceipt{Version: "ai-sdlc.publication-receipt/v1", Kind: kind, SHA: strings.Repeat("d", 40)}
		switch kind {
		case "tree":
			receipt.SHA = strings.Repeat("e", 40)
		case "republish":
			receipt.Branch, receipt.PullRequest = publishedBranch, 17
		}
		if e = f.DB.AcknowledgePublicationEffect(ctx, effect, receipt); e != nil {
			t.Fatal(kind, e)
		}
	}
	return claim
}

// settle moves a request's claim end past the reconciliation settle window.
func settle(t *testing.T, f execution.PublishedMergeTestFixture, id string) {
	t.Helper()
	if _, e := f.Admin.Pool.Exec(`UPDATE publication_requests SET claim_until=clock_timestamp()-interval '3 minutes' WHERE id=$1`, id); e != nil {
		t.Fatal(e)
	}
}

// A republish whose outcome is uncertain quarantines publication only until
// it settles: a branch read at the parent or at a third commit records it
// not applied (the conditional update can no longer apply), and the queue
// runs again.
func TestRepublishReadAwayFromTheCommitIsNotApplied(t *testing.T) {
	f := execution.NewPublishedMergeTestFixture(t)
	ctx := context.Background()
	child := "execution-" + strings.Repeat("5", 64)
	l := insertExternalRound(t, f, externalRoundRow{round: 1, parent: publishedHead, state: "planned", handoff: handoffID('1'), childCandidate: child, startID: "execution-" + strings.Repeat("2", 64)})
	id := externalRepublication(t, f, l.ID(), child, "4")
	claim := republishJournal(t, f, id, false)
	if f.DB.StopPublication(ctx, claim, "uncertain") != nil {
		t.Fatal("stop")
	}
	if blocked, e := f.DB.PublicationBlocked(ctx); e != nil || !blocked {
		t.Fatal("uncertain republish did not quarantine", blocked, e)
	}
	settle(t, f, id)
	pending, e := f.DB.PublicationReconciliations(ctx, 16)
	if e != nil || len(pending) != 1 || pending[0].Kind != "republish" || !pending[0].Consistent {
		t.Fatal("reconciliation", pending, e)
	}
	if e = f.DB.ResolvePublicationEffect(ctx, pending[0], nil); e != nil {
		t.Fatal("not applied refused", e)
	}
	if blocked, e := f.DB.PublicationBlocked(ctx); e != nil || blocked {
		t.Fatal("quarantine kept", blocked, e)
	}
	var notSent bool
	if e = f.Admin.Pool.QueryRow(`SELECT not_sent_at IS NOT NULL FROM publication_effects WHERE request_id=$1 AND kind='republish'`, id).Scan(&notSent); e != nil || !notSent {
		t.Fatal("republish not recorded not applied", notSent, e)
	}
	// The classification itself: at the parent or a third commit is not
	// applied; a missing branch stays unproven.
	if publicationrecovery.Classify(publication.EffectRepublish, publication.ObservedDifferent) != publicationrecovery.NotSent ||
		publicationrecovery.Classify(publication.EffectBranch, publication.ObservedAbsent) != publicationrecovery.Unproven {
		t.Fatal("classification")
	}
}

type recoveryObserver struct {
	state string
	seen  []publication.Expectation
}

func (o *recoveryObserver) Observe(_ context.Context, x publication.Expectation) (publication.Observation, error) {
	o.seen = append(o.seen, x)
	return publication.Observation{State: o.state}, nil
}

// The push landed (tree, commit and republish acknowledged) but
// FinishRepublication never ran (a crash, an expired claim, the deadline):
// once settled, the round is finished as pushed, even past its deadline,
// only from a fresh branch read exactly at the recorded commit.
func TestRecoverRepublicationAfterAFailedFinish(t *testing.T) {
	for _, scenario := range []string{"store", "reconciler", "branch-elsewhere", "merge-sent", "later-round"} {
		t.Run(scenario, func(t *testing.T) {
			f := execution.NewPublishedMergeTestFixture(t)
			ctx := context.Background()
			child := "execution-" + strings.Repeat("5", 64)
			l := insertExternalRound(t, f, externalRoundRow{round: 1, parent: publishedHead, state: "planned", handoff: handoffID('1'), childCandidate: child,
				startID: "execution-" + strings.Repeat("2", 64), deadline: 2 * time.Second})
			id := externalRepublication(t, f, l.ID(), child, "4")
			claim := republishJournal(t, f, id, true)
			if f.DB.StopPublication(ctx, claim, "uncertain") != nil {
				t.Fatal("stop")
			}
			// Not before the attempt settled.
			if pending, e := f.DB.ExternalRepublishRecoveries(ctx, 16); e != nil || len(pending) != 0 {
				t.Fatal("unsettled recovery listed", pending, e)
			}
			settle(t, f, id)
			// Past its deadline the round expires; it is still recovered.
			time.Sleep(2100 * time.Millisecond)
			if e := f.DB.ExpireExternalReviewRounds(ctx); e != nil {
				t.Fatal(e)
			}
			switch scenario {
			case "merge-sent":
				tx, e := f.Admin.Pool.Begin()
				if e != nil {
					t.Fatal(e)
				}
				if _, e = tx.Exec(`SET LOCAL session_replication_role = replica`); e != nil {
					t.Fatal(e)
				}
				if _, e = tx.Exec(`INSERT INTO merge_requests(id,publication_id,record_digest,gate_digest,authority_revision,payload_digest,payload,receipt,expires_at,gate,policy)
 VALUES('merge-'||repeat('1',64),$1,repeat('a',64),repeat('b',64),repeat('c',64),repeat('d',64),'{}','{}',clock_timestamp()+interval '1 minute','{}','{}')`, f.PublicationID); e != nil {
					t.Fatal(e)
				}
				if e = tx.Commit(); e != nil {
					t.Fatal(e)
				}
			case "later-round":
				insertExternalRound(t, f, externalRoundRow{round: 2, parent: publishedHead, state: "expired"})
			}
			pending, e := f.DB.ExternalRepublishRecoveries(ctx, 16)
			if scenario == "merge-sent" || scenario == "later-round" {
				if e != nil || len(pending) != 0 {
					t.Fatal("recovery listed", scenario, pending, e)
				}
				return
			}
			if e != nil || len(pending) != 1 {
				t.Fatal("recoveries", pending, e)
			}
			r := pending[0]
			if r.RequestID != id || r.RoundID != l.ID() || r.Branch != publishedBranch || r.PullRequest != 17 || r.ParentHeadSHA != publishedHead || r.CommitSHA != strings.Repeat("d", 40) || r.TreeSHA != strings.Repeat("e", 40) {
				t.Fatal("recovery", r)
			}
			observed := store.PublicationReceipt{Version: "ai-sdlc.publication-receipt/v1", Kind: "republish", SHA: r.CommitSHA, Branch: r.Branch, PullRequest: r.PullRequest, Observed: true}
			switch scenario {
			case "store":
				unobserved, other := observed, observed
				unobserved.Observed, other.SHA = false, strings.Repeat("7", 40)
				for _, bad := range []store.PublicationReceipt{unobserved, other} {
					if f.DB.RecoverRepublication(ctx, r, bad) == nil {
						t.Fatal("recovered without an exact observation", bad)
					}
				}
				if e = f.DB.RecoverRepublication(ctx, r, observed); e != nil {
					t.Fatal("recover", e)
				}
			case "reconciler", "branch-elsewhere":
				o := &recoveryObserver{state: publication.ObservedExact}
				want := publicationrecovery.Recovered
				if scenario == "branch-elsewhere" {
					o.state, want = publication.ObservedDifferent, publicationrecovery.Mismatch
				}
				step, attempted, e := (&publicationrecovery.Reconciler{DB: f.DB, Log: func(string, ...any) {}}).RecoverRepublications(ctx, o)
				if e != nil || !attempted || step.Outcome != want || len(o.seen) != 1 || o.seen[0].Branch != publishedBranch || o.seen[0].SHA != r.CommitSHA || o.seen[0].Source != publishedHead {
					t.Fatal("reconciler", step, attempted, e, o.seen)
				}
				if scenario == "branch-elsewhere" {
					var state string
					if f.Admin.Pool.QueryRow(`SELECT state FROM external_review_rounds WHERE id=$1`, l.ID()).Scan(&state); state != "expired" {
						t.Fatal("round changed without the push observed", state)
					}
					return
				}
			}
			var state, head, tree, republication, request string
			if e = f.Admin.Pool.QueryRow(`SELECT r.state,r.result_head,r.result_tree,r.republication_id,q.state FROM external_review_rounds r JOIN publication_requests q ON q.id=r.republication_id WHERE r.id=$1`, l.ID()).Scan(&state, &head, &tree, &republication, &request); e != nil ||
				state != "pushed" || head != r.CommitSHA || tree != r.TreeSHA || republication != id || request != "published" {
				t.Fatal("recovered round", state, head, tree, republication, request, e)
			}
			if h, tr, e := f.DB.ExternalReviewMergeHead(ctx, f.PublicationID, publishedHead, publishedTree); e != nil || h != r.CommitSHA || tr != r.TreeSHA {
				t.Fatal("merge head after recovery", h, tr, e)
			}
			if f.DB.RecoverRepublication(ctx, r, observed) == nil {
				t.Fatal("recovered twice")
			}
		})
	}
}

// A queued republication whose round is no longer live (expired, stopped,
// or with a merge sent) is expired at once instead of blocking the queue; a
// live round's republication stays queued.
func TestDeadRepublicationsNeverBlockTheQueue(t *testing.T) {
	f := execution.NewPublishedMergeTestFixture(t)
	ctx := context.Background()
	live := insertExternalRound(t, f, externalRoundRow{round: 1, parent: publishedHead, state: "planned", handoff: handoffID('1'), childCandidate: "execution-" + strings.Repeat("5", 64), startID: "execution-" + strings.Repeat("2", 64)})
	liveID := externalRepublication(t, f, live.ID(), "execution-"+strings.Repeat("5", 64), "4")
	if e := f.DB.ExpireDeadRepublications(ctx); e != nil {
		t.Fatal(e)
	}
	if next, e := f.DB.NextPublication(ctx); e != nil || next != liveID {
		t.Fatal("live republication not next", next, e)
	}
	if _, e := f.Admin.Pool.Exec(`UPDATE external_review_rounds SET state='expired',finished_at=clock_timestamp() WHERE id=$1`, live.ID()); e != nil {
		t.Fatal(e)
	}
	if e := f.DB.ExpireDeadRepublications(ctx); e != nil {
		t.Fatal(e)
	}
	var state, reason string
	if e := f.Admin.Pool.QueryRow(`SELECT state,reason FROM publication_requests WHERE id=$1`, liveID).Scan(&state, &reason); e != nil || state != "failed" || reason != "expired" {
		t.Fatal("dead republication kept", state, reason, e)
	}
	if next, e := f.DB.NextPublication(ctx); e != nil || next != "" {
		t.Fatal("dead republication still selected", next, e)
	}
}
