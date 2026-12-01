package flowconsole

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// Issue #898: a verification refusal recorded since 0050 carries the
// verifier's stop time (after the pods ran and were cleaned up) and the
// enumerated decide reason. A refusal without a stop record, or a stop that
// would precede the claim, keeps the last-effect time and no decision; an
// uncertain stop names no decision.
func TestVerificationRefusalCarriesItsStopTimeAndDecision(t *testing.T) {
	base := time.Date(2026, 12, 1, 8, 20, 32, 0, time.UTC)
	item := "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b"
	link := store.FlowLink{WorkItem: item, Attempt: 1, Repository: "example/app"}
	done := base.Add(6 * time.Second)
	stopped := base.Add(3*time.Minute + 40*time.Second)
	early := base.Add(-time.Minute)
	verdict := func(id string, state, reason, decision string, at *time.Time) store.FlowVerdict {
		return store.FlowVerdict{ID: id, FlowLink: link, State: state, Reason: reason, Cleanup: "complete", CreatedAt: base,
			ExpiresAt: base.Add(30 * time.Minute), Candidate: "execution-" + id, StoppedAt: at, Decision: decision}
	}
	j := store.FlowJournal{
		ObservedAt: base.Add(time.Hour),
		Verifications: []store.FlowVerdict{
			verdict("refused", "failed", "comparison-failed", "no-test-change", &stopped),
			verdict("legacy", "failed", "comparison-failed", "", nil),
			verdict("skewed", "failed", "comparison-failed", "regression", &early),
			verdict("uncertain", "failed", "uncertain", "", &stopped),
		},
	}
	for _, id := range []string{"refused", "legacy", "skewed", "uncertain"} {
		j.VerificationEffects = append(j.VerificationEffects, store.FlowEffect{Parent: id, Kind: "tests", CreatedAt: base.Add(time.Second), CompletedAt: &done})
	}
	seen := map[string]flowevent.Event{}
	for _, e := range Derive(j, DeriveOptions{}) {
		if e.Stage == "verification" && e.Step == "verdict" {
			seen[e.Attributes["reason"]+"/"+e.Time.Format(time.RFC3339)+"/"+e.Attributes["decision"]] = e
		}
	}
	claim := base.Add(time.Second)
	want := map[string]int64{
		"comparison-failed/" + stopped.Format(time.RFC3339) + "/no-test-change": ms(stopped.Sub(claim)),
		"comparison-failed/" + done.Format(time.RFC3339) + "/":                  ms(done.Sub(claim)), // legacy row
		"comparison-failed/" + done.Format(time.RFC3339) + "/regression":        ms(done.Sub(claim)), // stop before claim: time ignored, decision kept
		"uncertain/" + stopped.Format(time.RFC3339) + "/":                       ms(stopped.Sub(claim)),
	}
	if len(seen) != len(want) {
		t.Fatal("verdicts", seen)
	}
	for key, duration := range want {
		e, ok := seen[key]
		if !ok || e.DurationMs != duration || e.Validate() != nil {
			t.Fatal("verdict", key, ok, e.DurationMs, duration)
		}
	}
	if e := seen["comparison-failed/"+stopped.Format(time.RFC3339)+"/no-test-change"]; e.Kind != flowevent.KindFailed {
		t.Fatal("a decision refusal is a refusal", e.Kind)
	}
}

// Every decide reason the store accepts is a valid attribute value, so no
// recorded decision is ever dropped from the event.
func TestEveryDecisionIsAValidAttribute(t *testing.T) {
	for _, d := range store.VerificationDecisions {
		if attrs("decision", d)["decision"] != d {
			t.Fatal("decision dropped", d)
		}
	}
}

// The journal reader attaches a verification's stop record (0050), and a
// console role provisioned before its grant reads a partial journal whose
// refusal keeps the last-effect time.
func TestJournalReadsVerificationStopRecords(t *testing.T) {
	f := newJournalFixture(t)
	ctx := context.Background()
	refused := f.workItem(t, 533, "ready")
	rid, rows := split(t, f.execution(t, refused, 1, "stopped", "candidate-captured", -45, ""))
	verification := "verification-" + digest("v", refused)
	rows = append(rows,
		fmt.Sprintf(`INSERT INTO verification_requests(id,candidate_id,payload_digest,payload,receipt,expires_at,state,claim_token,claim_until,reason,cleanup_state,created_at)
 VALUES('%s','%s','%s','\x01','\x01',%s,'failed','%s',%s,'comparison-failed','complete',%s)`, verification, rid, digest(40), f.at(30), store.NewID(), f.at(0), f.at(-30)),
		fmt.Sprintf(`INSERT INTO verification_effects(request_id,kind,token,resource_name,resource_uid,created_at,completed_at) VALUES('%s','tests','%s','verify-%s-tests','%s',%s,%s)`, verification, store.NewID(), digest(41)[:32], store.NewID(), f.at(-29), f.at(-28)),
		fmt.Sprintf(`INSERT INTO verification_stops(verification_id,decision,stopped_at) VALUES('%s','no-test-change',%s)`, verification, f.at(-24)))
	f.seed(t, rows...)
	refusal := must(t, f.derive(t)["verification"], flowevent.KindFailed, "verdict", "comparison-failed")
	if !refusal.Time.Equal(f.now.Add(-24*time.Minute)) || refusal.Attributes["decision"] != "no-test-change" || refusal.DurationMs != 5*60000 {
		t.Fatalf("refusal %+v", refusal)
	}
	if _, err := f.admin.Pool.ExecContext(ctx, `REVOKE SELECT ON verification_stops FROM `+store.FlowConsoleRole); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, grant := range store.FlowConsoleGrants() {
			_, _ = f.admin.Pool.ExecContext(context.Background(), grant)
		}
	})
	j, err := store.ReadFlowJournal(ctx, f.console, f.now.Add(-24*time.Hour), 5000)
	if err != nil || !j.Partial {
		t.Fatal("partial journal read", err, j.Partial)
	}
	for _, v := range j.Verifications {
		if v.StoppedAt != nil || v.Decision != "" {
			t.Fatal("stop record read without its grant", v.ID)
		}
	}
	found := false
	for _, e := range Derive(j, DeriveOptions{}) {
		if e.Repository != f.repository || e.Stage != "verification" || e.Step != "verdict" {
			continue
		}
		found = true
		if !e.Time.Equal(f.now.Add(-28*time.Minute)) || e.Attributes["decision"] != "" {
			t.Fatalf("fallback refusal %+v", e)
		}
	}
	if !found {
		t.Fatal("fallback refusal missing")
	}
}
