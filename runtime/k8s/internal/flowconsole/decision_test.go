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
// uncertain stop names no decision. A stop recorded after the claim but
// before the last effect acknowledgement keeps its own time.
func TestVerificationRefusalCarriesItsStopTimeAndDecision(t *testing.T) {
	base := time.Date(2026, 12, 1, 8, 20, 32, 0, time.UTC)
	item := "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b"
	link := store.FlowLink{WorkItem: item, Attempt: 1, Repository: "example/app"}
	done := base.Add(6 * time.Second)
	stopped := base.Add(3*time.Minute + 40*time.Second)
	early := base.Add(-time.Minute)
	// Recorded after the claim but before the last effect acknowledgement
	// (#902): the stop record still decides the time.
	between, atClaim := base.Add(3*time.Second), base.Add(time.Second)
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
			verdict("between", "failed", "revoked", "", &between),
			verdict("at-claim", "failed", "comparison-failed", "invalid-delta", &atClaim),
		},
	}
	for _, id := range []string{"refused", "legacy", "skewed", "uncertain", "between", "at-claim"} {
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
		"revoked/" + between.Format(time.RFC3339) + "/":                         ms(between.Sub(claim)),
		"comparison-failed/" + atClaim.Format(time.RFC3339) + "/invalid-delta":  0, // at the claim itself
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

// Issue #902: a refusal first published from a partial journal (the
// console's role not yet granted verification_stops) is revised by the first
// complete read: it moves to the stop time and gains its decision, with a new
// cursor, without a console restart. Only the first complete read after a
// partial one revises, and no other event is revised.
func TestCollectorRevisesARefusalOnceTheJournalIsComplete(t *testing.T) {
	base := time.Date(2026, 12, 1, 8, 20, 32, 0, time.UTC)
	link := store.FlowLink{WorkItem: "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b", Attempt: 1, Repository: "example/app"}
	done, stopped := base.Add(6*time.Second), base.Add(3*time.Minute)
	journal := func(partial, record bool) store.FlowJournal {
		v := store.FlowVerdict{ID: "refused", FlowLink: link, State: "failed", Reason: "comparison-failed", Cleanup: "complete", CreatedAt: base,
			ExpiresAt: base.Add(30 * time.Minute), Candidate: "execution-refused"}
		if record {
			v.StoppedAt, v.Decision = &stopped, "regression"
		}
		return store.FlowJournal{ObservedAt: base.Add(time.Hour), Partial: partial, Verifications: []store.FlowVerdict{v},
			VerificationEffects: []store.FlowEffect{{Parent: "refused", Kind: "tests", CreatedAt: base.Add(time.Second), CompletedAt: &done}}}
	}
	verdicts := func(hub *Hub) []Entry {
		var out []Entry
		for _, e := range hub.Tail(0) {
			if e.Event.Stage == "verification" && e.Event.Step == "verdict" {
				out = append(out, e)
			}
		}
		return out
	}
	poll := func(hub *Hub, j store.FlowJournal) {
		collector := Collector{Hub: hub, Window: 24 * time.Hour, Limit: 10, Read: func(ctx context.Context, since time.Time, limit int) (store.FlowJournal, error) { return j, nil }}
		if _, err := collector.Poll(context.Background(), base.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}

	hub := NewHub(100, "journal")
	poll(hub, journal(true, false))
	first := verdicts(hub)
	if len(first) != 1 || !first[0].Event.Time.Equal(done) || first[0].Event.Attributes["decision"] != "" {
		t.Fatal("partial read", first)
	}
	retained := len(hub.Tail(0))
	poll(hub, journal(false, true))
	revised := verdicts(hub)
	if len(revised) != 1 || !revised[0].Event.Time.Equal(stopped) || revised[0].Event.Attributes["decision"] != "regression" ||
		revised[0].Cursor <= first[0].Cursor || revised[0].Event.ID != first[0].Event.ID || len(hub.Tail(0)) != retained {
		t.Fatal("refusal not revised by the complete read", revised)
	}
	if since, _, _ := hub.Since(first[0].Cursor, 0); len(since) != 1 || since[0].Event.ID != first[0].Event.ID {
		t.Fatal("a connected page does not receive the revision", since)
	}
	poll(hub, journal(false, true))
	if again := verdicts(hub); again[0].Cursor != revised[0].Cursor {
		t.Fatal("an unchanged event revised again")
	}
	// A read that is still partial never revises: after a complete read,
	// two partial reads (the grant revoked again) never downgrade the copy
	// to the last-effect time without its decision.
	downgrade := NewHub(100, "journal")
	poll(downgrade, journal(false, true))
	poll(downgrade, journal(true, false))
	poll(downgrade, journal(true, false))
	if v := verdicts(downgrade); len(v) != 1 || !v[0].Event.Time.Equal(stopped) || v[0].Event.Attributes["decision"] != "regression" {
		t.Fatal("a partial read downgraded a complete copy", v)
	}

	// Without a partial read before it, a complete read never revises.
	complete := NewHub(100, "journal")
	poll(complete, journal(false, false))
	poll(complete, journal(false, true))
	if v := verdicts(complete); len(v) != 1 || !v[0].Event.Time.Equal(done) {
		t.Fatal("a complete read revised a published event", v)
	}
}

// Revise replaces only retained events the filter admits whose content
// changed.
func TestHubRevisesOnlyAdmittedChangedEvents(t *testing.T) {
	at := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	ev := func(step string, attributes map[string]string) flowevent.Event {
		e := flowevent.Event{Version: flowevent.Version, ID: flowevent.NewID("hub-revise", step), Time: at, Component: flowevent.ComponentOf("verification"),
			Repository: "example/app", Issue: 1, WorkItem: "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b", Attempt: 1, Stage: "verification", Step: step,
			Kind: flowevent.KindFailed, Work: flowevent.Classify("verification", step), Diagnostic: "comparison-failed", Attributes: attributes}
		if err := e.Validate(); err != nil {
			t.Fatal(err)
		}
		return e
	}
	hub := NewHub(10, "journal")
	hub.Publish([]flowevent.Event{ev("verdict", nil), ev("repair", nil)})
	verdictOnly := func(e flowevent.Event) bool { return e.Step == "verdict" }
	if n := hub.Revise([]flowevent.Event{ev("verdict", nil), ev("repair", map[string]string{"status": "forwarded"})}, verdictOnly); n != 0 {
		t.Fatal("unchanged or unadmitted event revised", n)
	}
	changed := ev("verdict", map[string]string{"decision": "regression"})
	if n := hub.Revise([]flowevent.Event{changed, changed}, verdictOnly); n != 1 {
		t.Fatal("changed event not revised once", n)
	}
	events := hub.Events()
	if len(events) != 2 || events[0].Step != "repair" || events[1].Attributes["decision"] != "regression" {
		t.Fatal("revised history", events)
	}
	if n := hub.Revise([]flowevent.Event{ev("unknown", map[string]string{"decision": "regression"})}, func(flowevent.Event) bool { return true }); n != 0 || len(hub.Events()) != 2 {
		t.Fatal("an event never published was revised", n)
	}
	// A later time alone is a revision, and the de-duplication memory follows
	// it: forgetting ids older than the old time keeps the revised one.
	later := changed
	later.Time = at.Add(2 * time.Hour)
	if n := hub.Revise([]flowevent.Event{later}, verdictOnly); n != 1 {
		t.Fatal("a moved event not revised", n)
	}
	hub.Forget(at.Add(time.Hour), nil)
	if n := hub.Publish([]flowevent.Event{later}); n != 0 || len(hub.Events()) != 2 {
		t.Fatal("a revised event published again", n)
	}
	// Only refusals and stops of verification, failed review verdicts
	// (their findings, issue #1504) and failed repair decisions (a spent
	// repair budget, issue #1876) are revisable.
	for _, c := range []struct {
		stage, step, kind string
		want              bool
	}{{"verification", "verdict", flowevent.KindFailed, true}, {"verification", "verdict", flowevent.KindStoppedSafely, true},
		{"verification", "verdict", flowevent.KindCompleted, false}, {"review", "verdict", flowevent.KindFailed, true}, {"review", "verdict", flowevent.KindStoppedSafely, false},
		{"review", "verdict", flowevent.KindCompleted, false}, {"verification", "repair", flowevent.KindFailed, true},
		{"verification", "repair", flowevent.KindProgressed, false}, {"verification", "repair", flowevent.KindStoppedSafely, false}, {"generation", "repair", flowevent.KindFailed, false}} {
		if stopVerdict(flowevent.Event{Stage: c.stage, Step: c.step, Kind: c.kind}) != c.want {
			t.Fatal("revisable", c)
		}
	}
}

// Issue #902: the journal reader keeps only a decision of the closed set. A
// value outside it (impossible while 0050's constraint holds, so the
// disposable database drops it for this test) is read without its decision
// but with its stop time.
func TestJournalDropsAStopDecisionOutsideTheClosedSet(t *testing.T) {
	f := newJournalFixture(t)
	ctx := context.Background()
	var name, definition string
	if err := f.admin.Pool.QueryRowContext(ctx, `SELECT conname,pg_get_constraintdef(oid) FROM pg_constraint WHERE conrelid='verification_stops'::regclass AND contype='c'`).Scan(&name, &definition); err != nil {
		t.Fatal(err)
	}
	item := f.workItem(t, 534, "ready")
	rid, rows := split(t, f.execution(t, item, 1, "stopped", "candidate-captured", -45, ""))
	verification := "verification-" + digest("v", item)
	rows = append(rows,
		fmt.Sprintf(`INSERT INTO verification_requests(id,candidate_id,payload_digest,payload,receipt,expires_at,state,claim_token,claim_until,reason,cleanup_state,created_at)
 VALUES('%s','%s','%s','\x01','\x01',%s,'failed','%s',%s,'comparison-failed','complete',%s)`, verification, rid, digest(42), f.at(30), store.NewID(), f.at(0), f.at(-30)),
		fmt.Sprintf(`INSERT INTO verification_effects(request_id,kind,token,resource_name,resource_uid,created_at,completed_at) VALUES('%s','tests','%s','verify-%s-tests','%s',%s,%s)`, verification, store.NewID(), digest(43)[:32], store.NewID(), f.at(-29), f.at(-28)),
		`ALTER TABLE verification_stops DROP CONSTRAINT `+name,
		fmt.Sprintf(`INSERT INTO verification_stops(verification_id,decision,stopped_at) VALUES('%s','made-up',%s)`, verification, f.at(-24)))
	t.Cleanup(func() {
		_, _ = f.admin.Pool.ExecContext(context.Background(), `DELETE FROM verification_stops WHERE verification_id=$1`, verification)
		if _, err := f.admin.Pool.ExecContext(context.Background(), `ALTER TABLE verification_stops ADD CONSTRAINT `+name+` `+definition); err != nil {
			t.Error("constraint not restored", err)
		}
	})
	f.seed(t, rows...)
	refusal := must(t, f.derive(t)["verification"], flowevent.KindFailed, "verdict", "comparison-failed")
	if !refusal.Time.Equal(f.now.Add(-24*time.Minute)) || refusal.Attributes["decision"] != "" {
		t.Fatalf("refusal %+v", refusal)
	}
}

// Issue #902: a revision that moves the oldest retained entry to the end is
// not an eviction, so a client resuming before it sees no gap; a capacity
// eviction still is one.
func TestHubRevisionOpensNoGap(t *testing.T) {
	at := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	ev := func(step string, attributes map[string]string) flowevent.Event {
		e := flowevent.Event{Version: flowevent.Version, ID: flowevent.NewID("hub-gap", step), Time: at, Component: flowevent.ComponentOf("verification"),
			Repository: "example/app", Issue: 1, WorkItem: "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b", Attempt: 1, Stage: "verification", Step: step,
			Kind: flowevent.KindFailed, Work: flowevent.Classify("verification", step), Diagnostic: "comparison-failed", Attributes: attributes}
		if err := e.Validate(); err != nil {
			t.Fatal(err)
		}
		return e
	}
	hub := NewHub(2, "journal")
	hub.Publish([]flowevent.Event{ev("verdict", nil), ev("repair", nil), ev("stop", nil)}) // cursor 1 evicted
	if _, _, gap := hub.Since(1, 0); gap {
		t.Fatal("a client holding the evicted entry sees a gap")
	}
	if _, _, gap := hub.Since(0, 0); gap {
		t.Fatal("a new client sees a gap")
	}
	hub.Revise([]flowevent.Event{ev("repair", map[string]string{"status": "forwarded"})}, func(flowevent.Event) bool { return true })
	if entries, _, gap := hub.Since(1, 0); gap || len(entries) != 2 {
		t.Fatal("a revision opened a gap", gap, len(entries))
	}
	hub.Publish([]flowevent.Event{ev("cleanup", nil)}) // evicts cursor 3
	if _, _, gap := hub.Since(1, 0); !gap {
		t.Fatal("an eviction after the client's cursor is not a gap")
	}
}
