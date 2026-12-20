package execution_test

import (
	"context"
	"errors"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/cifailure"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/cifailureflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
)

// ciDerivingPlanner is the stage-2 CI-failure repair planner on the external
// repair fixture: journal and signing identity installed, as the release
// manager wires it with AI_SDLC_EXTERNAL_REVIEW.
func ciDerivingPlanner(f *derivationFixture, checks *ciFailedChecks) cifailureflow.Planner {
	cfg := cifailure.Default()
	cfg.Enabled = true
	return cifailureflow.Planner{Rounds: f.ReleaseManager, DB: f.ReleaseManager, Checks: checks,
		Policy: func() (cifailure.Config, error) { return cfg, nil },
		Identity: func() (authority.Policy, authority.Identity, error) {
			return f.Policy, f.Identities["release-manager"], nil
		}}
}

func ciSubject(f *derivationFixture) cifailureflow.Subject {
	return cifailureflow.Subject{PublicationID: f.PublicationID, CandidateID: f.CandidateID, Expected: f.subject.Expected}
}

// The CI round's signed derivation command derives through the shared
// orchestrator pipeline: check-kind items pass the assignment's shape, the
// child reservation is taken and the execute-work command is queued.
func TestCIFailureRoundDerivesThroughTheSharedPipeline(t *testing.T) {
	f := newDerivationFixture(t)
	ctx := context.Background()
	planner := ciDerivingPlanner(f, &ciFailedChecks{})
	out, e := planner.Step(ctx, ciSubject(f))
	if e != nil || out.State != "derived" || out.Checks != 1 {
		t.Fatal("step", out, e)
	}
	var items []byte
	var lineage []byte
	if e := f.Admin.Pool.QueryRow(`SELECT lineage,items FROM external_review_rounds WHERE publication_id=$1`, f.PublicationID).Scan(&lineage, &items); e != nil {
		t.Fatal(e)
	}
	var l externalreview.Lineage
	decoded, e := externalreview.DecodeItems(items)
	if e != nil || authority.DecodeStrict(lineage, &l) != nil || !(externalreview.Assignment{Lineage: l, Items: decoded}).Valid() ||
		externalreview.ItemsKind(decoded) != "check" {
		t.Fatal("check round shape", e)
	}
	payload, receipt, c := f.handoff(t)
	if c.Reference.Round != 1 || c.Reference.StartCandidateID != f.CandidateID {
		t.Fatal("command reference", c.Reference)
	}
	if _, e := f.relay(t, f.inputs, payload, receipt); e != nil {
		t.Fatal("derive", e)
	}
	if n := f.count(t, `SELECT count(*) FROM external_repair_executions WHERE round_id=$1`, c.Reference.RoundID); n != 1 {
		t.Fatal("no child reserved", n)
	}
	if n := f.count(t, `SELECT count(*) FROM authorized_outbox WHERE operation='execute-work'`); n == 0 {
		t.Fatal("no child command queued")
	}
	if out, e := planner.Step(ctx, ciSubject(f)); e != nil || out.State != "round-open" {
		t.Fatal("open round", out, e)
	}
}

// A CI round recorded just before a failed hand-off is handed off on the next
// step with its recorded lineage, never re-planned — the same crash recovery
// the review pipeline gets.
func TestCIFailureRepairHandsOffARoundRecordedBeforeACrash(t *testing.T) {
	f := newDerivationFixture(t)
	ctx := context.Background()
	planner := ciDerivingPlanner(f, &ciFailedChecks{})
	identity := planner.Identity
	planner.Identity = func() (authority.Policy, authority.Identity, error) {
		return authority.Policy{}, authority.Identity{}, errors.New("unavailable")
	}
	if _, e := planner.Step(ctx, ciSubject(f)); !errors.Is(e, cifailureflow.ErrPlanner) {
		t.Fatal("hand-off without identity succeeded", e)
	}
	var id string
	if e := f.Admin.Pool.QueryRow(`SELECT id FROM external_review_rounds WHERE publication_id=$1 AND state='planned' AND handoff_id IS NULL`, f.PublicationID).Scan(&id); e != nil {
		t.Fatal("round not recorded", e)
	}
	planner.Identity = identity
	if out, e := planner.Step(ctx, ciSubject(f)); e != nil || out.State != "derived" {
		t.Fatal("re-handoff", out, e)
	}
	_, _, c := f.handoff(t)
	var handoff string
	if e := f.Admin.Pool.QueryRow(`SELECT handoff_id FROM external_review_rounds WHERE id=$1`, id).Scan(&handoff); e != nil || handoff != c.ID() {
		t.Fatal("handoff binding", handoff, e)
	}
}

// The journal refuses the second CI round the planner never plans: even a
// hand-built row collides with the open round's unique index and, once the
// publication stopped, with PlanCIFailureRound's late-round refusal.
func TestCIFailureRepairSpentBudgetCannotRecord(t *testing.T) {
	f := newDerivationFixture(t)
	ctx := context.Background()
	planner := ciDerivingPlanner(f, &ciFailedChecks{})
	if out, e := planner.Step(ctx, ciSubject(f)); e != nil || out.State != "derived" {
		t.Fatal("step", out, e)
	}
	// A new failure on the same head while the round is open: round-open,
	// nothing re-recorded.
	if out, e := planner.Step(ctx, ciSubject(f)); e != nil || out.State != "round-open" {
		t.Fatal("open round", out, e)
	}
	if _, e := f.Admin.Pool.Exec(`UPDATE external_review_rounds SET state='expired',finished_at=clock_timestamp(),deadline_at=created_at+interval '1 millisecond' WHERE publication_id=$1`, f.PublicationID); e != nil {
		t.Fatal(e)
	}
	// The expired CI round spent the budget: no forge read, no new round.
	if out, e := planner.Step(ctx, ciSubject(f)); e != nil || out.State != "budget-exhausted" {
		t.Fatal("spent budget", out, e)
	}
	if n := f.count(t, `SELECT count(*) FROM external_review_rounds WHERE publication_id=$1`, f.PublicationID); n != 1 {
		t.Fatal("a second round recorded", n)
	}
}
