package execution_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/delivery"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/execution"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreviewflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergegate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

type derivationFixture struct {
	execution.ExternalRepairFixtureForTest
	planner externalreviewflow.Planner
	subject externalreviewflow.Subject
	forge   *plannerForge
	inputs  func(context.Context) (externalreviewflow.DeriveInputs, error)
}

func newDerivationFixture(t *testing.T) *derivationFixture {
	t.Helper()
	f := &derivationFixture{ExternalRepairFixtureForTest: execution.NewExternalRepairFixtureForTest(t), forge: &plannerForge{}}
	cfg := enabledPolicy()
	threads := &plannerThreads{threads: []externalreview.Thread{{ID: "PRRT_bot", CommentID: 1, Author: "coderabbitai", Path: "src/main/java/A.java", Line: 3, Body: "The assertion is vacuous."}}}
	f.planner = externalreviewflow.Planner{DB: f.ReleaseManager, Policy: func() (externalreview.Config, error) { return cfg, nil }, Threads: threads, Forge: f.forge,
		Identity: func() (authority.Policy, authority.Identity, error) {
			return f.Policy, f.Identities["release-manager"], nil
		}}
	f.subject = externalreviewflow.Subject{PublicationID: f.PublicationID, CandidateID: f.CandidateID, Scope: plannerScope{},
		Expected: mergegate.Expected{Repository: f.Policy.Repository, PullRequest: 42, HeadSHA: strings.Repeat("c", 40), BaseSHA: f.Command.SourceSHA, Branch: "ai-sdlc/issue-3-" + strings.Repeat("a", 32)}}
	f.inputs = func(context.Context) (externalreviewflow.DeriveInputs, error) {
		return externalreviewflow.DeriveInputs{Policy: f.Policy, Identity: f.Identities["orchestrator"], Intake: f.Intake, Runtime: f.Runtime, Profile: f.Profile}, nil
	}
	return f
}

func (f *derivationFixture) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if e := f.Admin.Pool.QueryRow(query, args...).Scan(&n); e != nil {
		t.Fatal(e)
	}
	return n
}

// relay delivers the latest outbox record of operation through the
// orchestrator's authenticated inbox, as the relay would.
func (f *derivationFixture) relay(t *testing.T, load externalreviewflow.DeriveLoader, payload []byte, receipt authority.Receipt) (bool, error) {
	t.Helper()
	path := "/internal/" + externalreview.Operation
	transport, e := f.Identities["relay"].Carry(f.Policy, receipt, http.MethodPost, path, time.Now())
	if e != nil {
		t.Fatal(e)
	}
	envelope := delivery.Envelope{Receipt: receipt, Transport: transport, Payload: payload}
	_, duplicate, e := (delivery.Inbox{DB: f.Orchestrator, Target: "orchestrator"}).Accept(context.Background(), f.Policy, envelope, externalreview.Operation, http.MethodPost, path, time.Now(), externalreviewflow.DeriveEffect(load))
	return duplicate, e
}

func (f *derivationFixture) handoff(t *testing.T) ([]byte, authority.Receipt, externalreview.Command) {
	t.Helper()
	var payload, raw []byte
	if e := f.Admin.Pool.QueryRow(`SELECT payload,receipt FROM authorized_outbox WHERE operation=$1 ORDER BY created_at DESC LIMIT 1`, externalreview.Operation).Scan(&payload, &raw); e != nil {
		t.Fatal(e)
	}
	var receipt authority.Receipt
	var c externalreview.Command
	if json.Unmarshal(raw, &receipt) != nil || json.Unmarshal(payload, &c) != nil {
		t.Fatal("handoff record")
	}
	return payload, receipt, c
}

// resign signs a changed derivation command as the release manager would.
func (f *derivationFixture) resign(t *testing.T, c externalreview.Command) ([]byte, authority.Receipt) {
	t.Helper()
	raw, _ := json.Marshal(c)
	receipt, e := f.Identities["release-manager"].Seal(f.Policy, c.ID(), externalreview.Operation, raw)
	if e != nil {
		t.Fatal(e)
	}
	return raw, receipt
}

// A plan-ready round is recorded and handed off exactly once; the next step
// only reports the repair in progress.
func TestExternalRepairRoundIsRecordedAndHandedOffOnce(t *testing.T) {
	f := newDerivationFixture(t)
	ctx := context.Background()
	out, e := f.planner.Step(ctx, f.subject)
	if e != nil || out.State != "derived" || out.Items != 1 {
		t.Fatal("first step", out, e)
	}
	if n := f.count(t, `SELECT count(*) FROM external_review_rounds WHERE state='planned' AND handoff_id IS NOT NULL`); n != 1 {
		t.Fatal("round not handed off", n)
	}
	if out, e = f.planner.Step(ctx, f.subject); e != nil || out.State != "repair-in-progress" {
		t.Fatal("second step", out, e)
	}
	if n := f.count(t, `SELECT count(*) FROM authorized_outbox WHERE operation=$1`, externalreview.Operation); n != 1 {
		t.Fatal("round handed off twice", n)
	}
	_, _, c := f.handoff(t)
	var handoff string
	if f.Admin.Pool.QueryRow(`SELECT handoff_id FROM external_review_rounds`).Scan(&handoff) != nil || handoff != c.ID() || c.Reference.StartCandidateID != f.CandidateID || c.WorkItemID != f.Command.WorkItemID {
		t.Fatal("handoff binding", handoff, c)
	}
}

// A round recorded just before a failed hand-off is handed off on the next
// step with its recorded lineage, never re-planned.
func TestExternalRepairUnhandedRoundIsHandedOffWithItsLineage(t *testing.T) {
	f := newDerivationFixture(t)
	ctx := context.Background()
	identity := f.planner.Identity
	f.planner.Identity = func() (authority.Policy, authority.Identity, error) {
		return authority.Policy{}, authority.Identity{}, errors.New("unavailable")
	}
	if _, e := f.planner.Step(ctx, f.subject); e == nil {
		t.Fatal("hand-off without identity succeeded")
	}
	var id string
	if f.Admin.Pool.QueryRow(`SELECT id FROM external_review_rounds WHERE state='planned' AND handoff_id IS NULL`).Scan(&id) != nil {
		t.Fatal("round not recorded")
	}
	f.planner.Identity = identity
	if out, e := f.planner.Step(ctx, f.subject); e != nil || out.State != "derived" {
		t.Fatal("re-handoff", out, e)
	}
	_, _, c := f.handoff(t)
	if c.Reference.RoundID != id || f.count(t, `SELECT count(*) FROM external_review_rounds`) != 1 {
		t.Fatal("re-handoff re-planned the round")
	}
}

// The orchestrator derives exactly one child per round, bound to the round,
// the start candidate and a new bounded allowance, and refuses tampered,
// stale or expired derivations.
func TestExternalRepairDerivesOneChildAndRefusesStaleDerivations(t *testing.T) {
	f := newDerivationFixture(t)
	ctx := context.Background()
	// The shortest round deadline is shorter than a command lifetime, so the
	// child expires with its round.
	cfg := enabledPolicy()
	cfg.DeadlineSeconds = externalreview.MinDeadlineSeconds
	f.planner.Policy = func() (externalreview.Config, error) { return cfg, nil }
	if out, e := f.planner.Step(ctx, f.subject); e != nil || out.State != "derived" {
		t.Fatal("hand-off", out, e)
	}
	payload, receipt, c := f.handoff(t)

	// Changed inputs refuse before any write.
	for name, change := range map[string]func(*externalreviewflow.DeriveInputs){
		"profile": func(in *externalreviewflow.DeriveInputs) {
			in.Runtime.Profile.MaxSeconds++
			raw, _ := json.Marshal(in.Runtime.Profile)
			in.Profile = raw
		},
		"model":    func(in *externalreviewflow.DeriveInputs) { in.Runtime.Model.Limits.Calls++ },
		"identity": func(in *externalreviewflow.DeriveInputs) { in.Identity = f.Identities["release-manager"] },
	} {
		load := func(ctx context.Context) (externalreviewflow.DeriveInputs, error) {
			in, e := f.inputs(ctx)
			change(&in)
			return in, e
		}
		if _, e := f.relay(t, load, payload, receipt); e == nil {
			t.Fatal("changed inputs derived", name)
		}
	}
	// Tampered commands, even signed by the release manager and journaled as
	// the round's hand-off (fixture-only: the round is pointed at the
	// tampered command, so the checks behind the hand-off binding refuse it).
	for name, mutate := range map[string]func(*externalreview.Command){
		"feedback": func(c *externalreview.Command) { c.Reference.FeedbackSHA256 = strings.Repeat("f", 64) },
		"start":    func(c *externalreview.Command) { c.Reference.StartCandidateID = "execution-" + strings.Repeat("9", 64) },
		"tree":     func(c *externalreview.Command) { c.Reference.StartTreeSHA256 = strings.Repeat("9", 64) },
		"work":     func(c *externalreview.Command) { c.WorkItemID = "11111111-1111-4111-8111-111111111111" },
		"reissued": func(c *externalreview.Command) { c.ExpiresAt-- },
	} {
		changed := c
		mutate(&changed)
		raw, signed := f.resign(t, changed)
		if name != "reissued" {
			if _, e := f.Admin.Pool.Exec(`UPDATE external_review_rounds SET handoff_id=$1`, changed.ID()); e != nil {
				t.Fatal(e)
			}
		}
		_, e := f.relay(t, f.inputs, raw, signed)
		if _, err := f.Admin.Pool.Exec(`UPDATE external_review_rounds SET handoff_id=$1`, c.ID()); err != nil {
			t.Fatal(err)
		}
		if e == nil {
			t.Fatal("tampered derivation accepted", name)
		}
	}
	if n := f.count(t, `SELECT count(*) FROM external_repair_executions`); n != 0 {
		t.Fatal("refused derivation wrote a child", n)
	}

	if duplicate, e := f.relay(t, f.inputs, payload, receipt); e != nil || duplicate {
		t.Fatal("derive", duplicate, e)
	}
	if duplicate, e := f.relay(t, f.inputs, payload, receipt); e != nil || !duplicate {
		t.Fatal("redelivery", duplicate, e)
	}
	var child []byte
	var attempt, calls int
	if e := f.Admin.Pool.QueryRow(`SELECT x.child_payload,x.attempt,b.max_calls FROM external_repair_executions x JOIN external_repair_model_budgets b ON b.allocation_id=x.child_allocation_id WHERE x.round_id=$1 AND b.state='reserved'`, c.Reference.RoundID).Scan(&child, &attempt, &calls); e != nil {
		t.Fatal("reservation", e)
	}
	var command execution.Command
	if json.Unmarshal(child, &command) != nil || command.Attempt != f.Command.Attempt+1 || attempt != command.Attempt || command.Repair != nil || command.ExternalReview == nil ||
		*command.ExternalReview != c.Reference || command.ExpiresAt != c.Reference.DeadlineAt || calls != f.Runtime.Model.Limits.Calls || command.SourceSHA != f.Command.SourceSHA {
		t.Fatal("child command", command)
	}
	var sent []byte
	if e := f.Admin.Pool.QueryRow(`SELECT receipt FROM authorized_outbox WHERE operation='execute-work' AND event_id=$1`, command.ID()).Scan(&sent); e != nil {
		t.Fatal("execute-work not appended", e)
	}
	var signed authority.Receipt
	if json.Unmarshal(sent, &signed) != nil {
		t.Fatal("receipt")
	}
	if _, e := execution.Verify(f.Policy, signed, child, time.Now()); e != nil {
		t.Fatal("child does not verify", e)
	}
	// A second command for the same round cannot derive a second child.
	again := c
	again.ExpiresAt--
	raw, resigned := f.resign(t, again)
	if _, e := f.relay(t, f.inputs, raw, resigned); e == nil || f.count(t, `SELECT count(*) FROM external_repair_executions`) != 1 {
		t.Fatal("second child derived", e)
	}
}

// An expired round derives nothing.
func TestExternalRepairExpiredRoundDerivesNothing(t *testing.T) {
	f := newDerivationFixture(t)
	if out, e := f.planner.Step(context.Background(), f.subject); e != nil || out.State != "derived" {
		t.Fatal("hand-off", out, e)
	}
	payload, receipt, _ := f.handoff(t)
	if _, e := f.Admin.Pool.Exec(`UPDATE external_review_rounds SET state='expired',finished_at=clock_timestamp()`); e != nil {
		t.Fatal(e)
	}
	if _, e := f.relay(t, f.inputs, payload, receipt); e == nil || f.count(t, `SELECT count(*) FROM external_repair_executions`) != 0 {
		t.Fatal("expired round derived", e)
	}
}

// After a pushed round, the next round's parent is the pushed head: a pull
// request still at the published head is refused, and the orchestrator
// derives the next round only from the previous round's own child.
func TestExternalRepairNextRoundFollowsThePushedChain(t *testing.T) {
	f := newDerivationFixture(t)
	ctx := context.Background()
	cfg := enabledPolicy()
	cfg.MaxRounds = 2
	f.planner.Policy = func() (externalreview.Config, error) { return cfg, nil }
	if out, e := f.planner.Step(ctx, f.subject); e != nil || out.State != "derived" {
		t.Fatal("round 1", out, e)
	}
	payload, receipt, _ := f.handoff(t)
	if _, e := f.relay(t, f.inputs, payload, receipt); e != nil {
		t.Fatal("derive round 1", e)
	}
	pushed := strings.Repeat("d", 40)
	// A push recorded with the original publication as its republication is
	// not a push of round 1's child: the planner refuses the journal.
	if _, e := f.Admin.Pool.Exec(`UPDATE external_review_rounds SET state='pushed',result_head=$1,result_tree=repeat('e',40),republication_id=$2,finished_at=clock_timestamp()`, pushed, f.PublicationID); e != nil {
		t.Fatal(e)
	}
	f.subject.Expected.HeadSHA = pushed
	f.planner.Threads = &plannerThreads{threads: []externalreview.Thread{{ID: "PRRT_next", CommentID: 2, Author: "coderabbitai", Path: "src/main/java/B.java", Body: "Another finding."}}}
	if _, e := f.planner.Step(ctx, f.subject); e == nil || f.count(t, `SELECT count(*) FROM external_review_rounds`) != 1 {
		t.Fatal("a push of another candidate was accepted as round 1's", e)
	}
	f.subject.Expected.HeadSHA = strings.Repeat("c", 40)
	// Fixture-only: the republish stage's rows for round 1's own child (the
	// child itself never ran here).
	var round1, child1 string
	if e := f.Admin.Pool.QueryRow(`SELECT round_id,child_request_id FROM external_repair_executions`).Scan(&round1, &child1); e != nil {
		t.Fatal(e)
	}
	republication := execution.InsertRepublicationForTest(t, f.Admin, round1, child1, f.CandidateID, "published", '9')
	if _, e := f.Admin.Pool.Exec(`UPDATE external_review_rounds SET republication_id=$1`, republication); e != nil {
		t.Fatal(e)
	}
	f.planner.Threads = &plannerThreads{threads: []externalreview.Thread{{ID: "PRRT_next", CommentID: 2, Author: "coderabbitai", Path: "src/main/java/B.java", Body: "Another finding."}}}
	if out, e := f.planner.Step(ctx, f.subject); e != nil || out.State != "lineage-refused" {
		t.Fatal("published head accepted after a push", out, e)
	}
	f.subject.Expected.HeadSHA = pushed
	// Round 2 is recorded; its hand-off starts from round 1's own child,
	// which never captured a candidate in this fixture, so the release
	// manager signs nothing yet.
	outbox := f.count(t, `SELECT count(*) FROM authorized_outbox WHERE operation=$1`, externalreview.Operation)
	if _, e := f.planner.Step(ctx, f.subject); e == nil || f.count(t, `SELECT count(*) FROM authorized_outbox WHERE operation=$1`, externalreview.Operation) != outbox {
		t.Fatal("round 2 handed off from an uncaptured child", e)
	}
	// A round 2 command starting from the published candidate instead (as
	// a forged or stale release manager would sign it) is refused by the
	// orchestrator: it derives the next round only from the previous
	// round's own child.
	_, _, first := f.handoff(t)
	var round2 string
	var deadline time.Time
	if e := f.Admin.Pool.QueryRow(`SELECT id,deadline_at FROM external_review_rounds WHERE round=2`).Scan(&round2, &deadline); e != nil {
		t.Fatal(e)
	}
	forged := first
	forged.Reference.RoundID, forged.Reference.Round, forged.Reference.ParentHeadSHA, forged.Reference.DeadlineAt = round2, 2, pushed, deadline.UnixMilli()
	var lineageRaw []byte
	if e := f.Admin.Pool.QueryRow(`SELECT lineage FROM external_review_rounds WHERE id=$1`, round2).Scan(&lineageRaw); e != nil {
		t.Fatal(e)
	}
	var l2 externalreview.Lineage
	if e := json.Unmarshal(lineageRaw, &l2); e != nil {
		t.Fatal(e)
	}
	forged.Reference.FeedbackSHA256 = l2.FeedbackSHA256
	forged.ExpiresAt = min(l2.DeadlineAt, time.Now().Add(externalreviewflow.MaxHandoffLifetime).UnixMilli())
	if !forged.Reference.Binds(l2) || forged.Reference.StartCandidateID != f.CandidateID {
		t.Fatal("forged round 2 reference", forged.Reference)
	}
	if _, e := f.Admin.Pool.Exec(`UPDATE external_review_rounds SET handoff_id=$2 WHERE id=$1`, round2, forged.ID()); e != nil {
		t.Fatal(e)
	}
	payload, receipt = f.resign(t, forged)
	if _, e := f.relay(t, f.inputs, payload, receipt); e == nil || f.count(t, `SELECT count(*) FROM external_repair_executions`) != 1 {
		t.Fatal("round 2 derived from a candidate other than round 1's child", e)
	}
}

// The journal hands a round off once, only while it is planned and live.
func TestExternalRepairHandOffJournal(t *testing.T) {
	f := newDerivationFixture(t)
	ctx := context.Background()
	if out, e := f.planner.Step(ctx, f.subject); e != nil || out.State != "derived" {
		t.Fatal("hand-off", out, e)
	}
	var id string
	if f.Admin.Pool.QueryRow(`SELECT id FROM external_review_rounds`).Scan(&id) != nil {
		t.Fatal("round")
	}
	other := "external-repair-command-" + strings.Repeat("9", 64)
	handOff := func() error {
		return f.ReleaseManager.WithTx(ctx, func(tx *sql.Tx) error { return store.HandOffExternalRepairRound(ctx, tx, id, other) })
	}
	if handOff() == nil {
		t.Fatal("round handed off twice")
	}
	if _, e := f.Admin.Pool.Exec(`UPDATE external_review_rounds SET handoff_id=NULL`); e != nil {
		t.Fatal(e)
	}
	if _, e := f.Admin.Pool.Exec(`UPDATE external_review_rounds SET state='expired',finished_at=clock_timestamp()`); e != nil {
		t.Fatal(e)
	}
	if handOff() == nil {
		t.Fatal("ended round handed off")
	}
	if _, e := f.Admin.Pool.Exec(`UPDATE external_review_rounds SET state='planned',finished_at=NULL,deadline_at=created_at+interval '1 millisecond'`); e != nil {
		t.Fatal(e)
	}
	if handOff() == nil {
		t.Fatal("round past its deadline handed off")
	}
}
