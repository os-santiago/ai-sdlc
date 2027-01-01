package execution

import (
	"bytes"
	"context"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/platform/metrics"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// Issue #898: a decision refusal records, in its own transaction, the
// database time of the stop and the enumerated decide reason
// (verification_stops, 0050). The verifier is insert-only, never chooses the
// time, and can name a decision only for a decision refusal.
func TestVerificationRefusalRecordsItsDecisionAndStopTime(t *testing.T) {
	f, db, r := verificationClaimFixture(t)
	ctx := context.Background()
	// The verifier's grant, exactly as role provisioning gives it.
	if _, err := f.Admin.Pool.Exec(store.VerificationStopGrant); err != nil {
		t.Fatal(err)
	}
	c, err := db.ClaimVerification(ctx, r.ID, r.PayloadDigest)
	if err != nil {
		t.Fatal(err)
	}
	state := func() (s string) {
		if f.Admin.Pool.QueryRow(`SELECT state||':'||reason FROM verification_requests WHERE id=$1`, r.ID).Scan(&s) != nil {
			t.Fatal("state")
		}
		return s
	}
	stop := func() (decision string, at time.Time, n int) {
		if f.Admin.Pool.QueryRow(`SELECT count(*),COALESCE(max(decision),''),COALESCE(max(stopped_at),'epoch') FROM verification_stops WHERE verification_id=$1`, r.ID).Scan(&n, &decision, &at) != nil {
			t.Fatal("stop")
		}
		return decision, at, n
	}
	// A decision on a stop that is not a decision refusal, or outside the
	// closed set, changes nothing.
	for _, bad := range [][2]string{{"uncertain", "regression"}, {"comparison-failed", "made-up"}, {"comparison-failed", "Regression"}} {
		if db.StopVerificationWithDecision(ctx, c, bad[0], bad[1]) == nil {
			t.Fatal("an invalid decision was recorded", bad)
		}
	}
	if _, _, n := stop(); n != 0 || state() != "claimed:" {
		t.Fatal("a refused decision changed the journal", n, state())
	}
	var before time.Time
	if err = f.Admin.Pool.QueryRow(`SELECT clock_timestamp()`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if err = db.StopVerificationWithDecision(ctx, c, "comparison-failed", "no-test-change"); err != nil {
		t.Fatal(err)
	}
	decision, at, n := stop()
	if n != 1 || decision != "no-test-change" || at.Before(before) || state() != "failed:comparison-failed" {
		t.Fatal("refusal and its stop record not committed together", n, decision, at, before, state())
	}
	// Immutable and insert-only for the verifier: no rewrite, removal, read
	// or second record.
	for _, statement := range []string{`UPDATE verification_stops SET decision='regression'`, `DELETE FROM verification_stops`, `SELECT count(*) FROM verification_stops`,
		`INSERT INTO verification_stops(verification_id,decision,stopped_at) VALUES('` + r.ID + `','',clock_timestamp())`} {
		if _, err = db.Pool.ExecContext(ctx, statement); err == nil {
			t.Fatal("the verifier escaped insert-only", statement)
		}
	}
	if db.StopVerificationWithDecision(ctx, c, "comparison-failed", "regression") == nil {
		t.Fatal("a stopped verification stopped again")
	}
	// The database refuses a decision outside the set, and the verifier's
	// policy refuses a decision on a stop that is not a decision refusal.
	if _, err = f.Admin.Pool.Exec(`DELETE FROM verification_stops WHERE verification_id=$1`, r.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = f.Admin.Pool.Exec(`INSERT INTO verification_stops(verification_id,decision) VALUES($1,'made-up')`, r.ID); err == nil {
		t.Fatal("the schema admitted an unknown decision")
	}
	// Issue #902 (0051): a stop record is admitted only in the transaction
	// that wrote the request, as the stop does. A refusal recorded earlier
	// (here, in the committed stop above) never gains a record with a fresh
	// time afterwards.
	if _, err = db.Pool.ExecContext(ctx, `INSERT INTO verification_stops(verification_id,decision) VALUES($1,'no-test-change')`, r.ID); err == nil {
		t.Fatal("a stop record was added after the stop's transaction")
	}
	if _, err = db.Pool.ExecContext(ctx, `INSERT INTO verification_stops(verification_id) VALUES($1)`, r.ID); err == nil {
		t.Fatal("a stop time was added after the stop's transaction")
	}
	// inStop runs statement as the verifier in a transaction that first
	// wrote the request row, so each check below is the policy's state,
	// reason and decision rule, not the transaction binding.
	inStop := func(statement string) error {
		tx, err := db.Pool.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err = tx.ExecContext(ctx, `UPDATE verification_requests SET reason=reason WHERE id=$1`, r.ID); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.ExecContext(ctx, statement, r.ID); err != nil {
			return err
		}
		return tx.Commit()
	}
	if _, err = f.Admin.Pool.Exec(`UPDATE verification_requests SET reason='uncertain' WHERE id=$1`, r.ID); err != nil {
		t.Fatal(err)
	}
	if inStop(`INSERT INTO verification_stops(verification_id,decision) VALUES($1,'regression')`) == nil {
		t.Fatal("a decision was recorded on an uncertain stop")
	}
	if err = inStop(`INSERT INTO verification_stops(verification_id) VALUES($1)`); err != nil {
		t.Fatal("an uncertain stop could not record its time", err)
	}
	for _, statement := range []string{`UPDATE verification_requests SET reason='expired' WHERE id=$1`, `DELETE FROM verification_stops WHERE verification_id=$1`} {
		if _, err = f.Admin.Pool.Exec(statement, r.ID); err != nil {
			t.Fatal(err)
		}
	}
	if inStop(`INSERT INTO verification_stops(verification_id) VALUES($1)`) == nil {
		t.Fatal("a stop record was written for an expiry, which is not the verifier's stop")
	}
	// A request that was never claimed has no claim token: no stop record.
	if _, err = f.Admin.Pool.Exec(`UPDATE verification_requests SET reason='uncertain',claim_token=NULL,claim_until=NULL WHERE id=$1`, r.ID); err != nil {
		t.Fatal(err)
	}
	if inStop(`INSERT INTO verification_stops(verification_id) VALUES($1)`) == nil {
		t.Fatal("a stop record was written for a request without a claim")
	}
}

// Recording the stop never blocks the stop: a verifier without the 0050
// grant still records its refusal (readers fall back to the request's
// times), and the failure-summary refusal records candidate-failed.
func TestVerificationStopRecordNeverBlocksTheStop(t *testing.T) {
	f, db, r := verificationClaimFixture(t)
	ctx := context.Background()
	if _, err := f.Admin.Pool.Exec(`REVOKE ALL ON verification_stops FROM aisdlc_verifier`); err != nil {
		t.Fatal(err)
	}
	c, err := db.ClaimVerification(ctx, r.ID, r.PayloadDigest)
	if err != nil {
		t.Fatal(err)
	}
	if err = db.StopVerificationWithDecision(ctx, c, "comparison-failed", "regression"); err != nil {
		t.Fatal("a missing stop grant blocked the refusal", err)
	}
	var n int
	var s string
	if err = f.Admin.Pool.QueryRow(`SELECT (SELECT count(*) FROM verification_stops),state||':'||reason FROM verification_requests WHERE id=$1`, r.ID).Scan(&n, &s); err != nil || n != 0 || s != "failed:comparison-failed" {
		t.Fatal("refusal without its record", n, s, err)
	}

	f, db, r = verificationClaimFixture(t)
	for _, grant := range []string{store.VerificationFailureGrant, store.VerificationStopGrant} {
		if _, err = f.Admin.Pool.Exec(grant); err != nil {
			t.Fatal(err)
		}
	}
	if c, err = db.ClaimVerification(ctx, r.ID, r.PayloadDigest); err != nil {
		t.Fatal(err)
	}
	record := []byte(`{"version":"ai-sdlc.verification-failure/v1","summary":{"failingTests":["a.B.c"]}}`)
	if err = db.StopVerificationWithFailure(ctx, c, r.PayloadDigest, record); err != nil {
		t.Fatal(err)
	}
	if err = f.Admin.Pool.QueryRow(`SELECT decision FROM verification_stops WHERE verification_id=$1`, r.ID).Scan(&s); err != nil || s != store.VerificationFailureReason {
		t.Fatal("failure-summary refusal without its decision", s, err)
	}
}

// Issue #902 (0051): every stop path writes its stop record. The record is
// bound to the transaction that wrote the request row, and a refused insert
// is swallowed by its savepoint, so moving a stop UPDATE into a savepoint
// would silently drop records; this pins the uncertain stop path as well.
func TestVerificationUncertainStopRecordsItsTime(t *testing.T) {
	f, db, r := verificationClaimFixture(t)
	ctx := context.Background()
	if _, err := f.Admin.Pool.Exec(store.VerificationStopGrant); err != nil {
		t.Fatal(err)
	}
	c, err := db.ClaimVerification(ctx, r.ID, r.PayloadDigest)
	if err != nil {
		t.Fatal(err)
	}
	if err = db.StopVerification(ctx, c, "uncertain"); err != nil {
		t.Fatal(err)
	}
	var n int
	var decision string
	if err = f.Admin.Pool.QueryRow(`SELECT count(*),COALESCE(max(decision),'-') FROM verification_stops WHERE verification_id=$1`, r.ID).Scan(&n, &decision); err != nil || n != 1 || decision != "" {
		t.Fatal("uncertain stop without its record", n, decision, err)
	}
}

// Issue #1092 (0069): an infrastructure stop (uncertain, decision
// candidate-dependencies-unavailable) records its decision so the flow
// console can name it. It is recorded only under a live claim, never with a
// refusal, and the policy admits no other decision on an uncertain stop.
// Issue #1303 (0074) adds verification-timeout and
// verification-out-of-memory, under the same rules.
func TestVerificationInfrastructureStopRecordsItsDecision(t *testing.T) {
	for _, infrastructure := range store.VerificationInfrastructureDecisions {
		t.Run(infrastructure, func(t *testing.T) { verificationInfrastructureStopRecords(t, infrastructure) })
	}
}

func verificationInfrastructureStopRecords(t *testing.T, infrastructure string) {
	f, db, r := verificationClaimFixture(t)
	ctx := context.Background()
	if _, err := f.Admin.Pool.Exec(store.VerificationStopGrant); err != nil {
		t.Fatal(err)
	}
	c, err := db.ClaimVerification(ctx, r.ID, r.PayloadDigest)
	if err != nil {
		t.Fatal(err)
	}
	// Never on a refusal, a revocation or an expiry.
	for _, reason := range []string{"comparison-failed", "revoked", "expired"} {
		if db.StopVerificationWithDecision(ctx, c, reason, infrastructure) == nil {
			t.Fatal("an infrastructure decision was recorded on", reason)
		}
	}
	if err = db.StopVerificationWithDecision(ctx, c, "uncertain", infrastructure); err != nil {
		t.Fatal(err)
	}
	var n int
	var decision, state string
	if err = f.Admin.Pool.QueryRow(`SELECT count(*),COALESCE(max(s.decision),'-'),max(v.state||':'||v.reason) FROM verification_requests v LEFT JOIN verification_stops s ON s.verification_id=v.id WHERE v.id=$1`, r.ID).Scan(&n, &decision, &state); err != nil ||
		n != 1 || decision != infrastructure || state != "failed:uncertain" {
		t.Fatal("infrastructure stop and its decision not committed together", n, decision, state, err)
	}
	// The policy itself: in a transaction that wrote the request row, an
	// uncertain stop admits the infrastructure decision and no refusal's,
	// and a refusal admits no infrastructure decision.
	if _, err = f.Admin.Pool.Exec(`DELETE FROM verification_stops WHERE verification_id=$1`, r.ID); err != nil {
		t.Fatal(err)
	}
	inStop := func(reason, decision string) error {
		tx, err := db.Pool.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err = f.Admin.Pool.Exec(`UPDATE verification_requests SET reason=$2 WHERE id=$1`, r.ID, reason); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.ExecContext(ctx, `UPDATE verification_requests SET reason=reason WHERE id=$1`, r.ID); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO verification_stops(verification_id,decision) VALUES($1,$2)`, r.ID, decision); err != nil {
			return err
		}
		return tx.Rollback()
	}
	if err = inStop("uncertain", infrastructure); err != nil {
		t.Fatal("the policy refused the infrastructure decision on an uncertain stop", err)
	}
	if inStop("uncertain", "already-satisfied") == nil || inStop("comparison-failed", infrastructure) == nil {
		t.Fatal("the policy admitted a decision on the wrong stop")
	}
	if err = inStop("comparison-failed", "already-satisfied"); err != nil {
		t.Fatal("the policy refused a refusal's decision", err)
	}

	// A lapsed claim records a plain uncertain stop instead (the caller's
	// fallback, verificationflow.stopVerification), never the decision.
	f, db, r = verificationClaimFixture(t)
	if _, err = f.Admin.Pool.Exec(store.VerificationStopGrant); err != nil {
		t.Fatal(err)
	}
	if c, err = db.ClaimVerification(ctx, r.ID, r.PayloadDigest); err != nil {
		t.Fatal(err)
	}
	if _, err = f.Admin.Pool.Exec(`UPDATE verification_requests SET claim_until=clock_timestamp()-interval '1 second' WHERE id=$1`, r.ID); err != nil {
		t.Fatal(err)
	}
	if db.StopVerificationWithDecision(ctx, c, "uncertain", infrastructure) == nil {
		t.Fatal("an infrastructure decision was recorded under a lapsed claim")
	}
	if err = db.StopVerificationWithDecision(ctx, c, "uncertain", ""); err != nil {
		t.Fatal("the plain uncertain fallback stop was not recorded", err)
	}
	if err = f.Admin.Pool.QueryRow(`SELECT count(s.verification_id),COALESCE(max(s.decision),'x'),max(v.state||':'||v.reason)
 FROM verification_requests v LEFT JOIN verification_stops s ON s.verification_id=v.id WHERE v.id=$1`, r.ID).Scan(&n, &decision, &state); err != nil ||
		n != 1 || decision != "" || state != "failed:uncertain" {
		t.Fatal("the lapsed-claim fallback did not record a plain uncertain stop", n, decision, state, err)
	}
}

// Issue #1371 (0079): a no-failing-test refusal that an unconfirmed
// already-satisfied decision led to records the reviewer's outcome and the
// evidence kind in its stop record, on both stop paths. A detail outside the
// closed sets, or on another decision, is dropped without blocking the stop,
// and a verifier whose grant predates the columns records the stop without
// it.
func TestVerificationRefusalRecordsTheAlreadySatisfiedDetail(t *testing.T) {
	ctx := context.Background()
	record := func(t *testing.T, f *lifecycleFixture, id string) (decision, review, evidence string) {
		t.Helper()
		if err := f.Admin.Pool.QueryRow(`SELECT decision,review,evidence FROM verification_stops WHERE verification_id=$1`, id).Scan(&decision, &review, &evidence); err != nil {
			t.Fatal("no stop record", err)
		}
		return decision, review, evidence
	}
	for name, c := range map[string]struct {
		decision string
		detail   store.VerificationStopDetail
		want     [3]string
	}{
		"disagreed new tests (#103)": {"no-failing-test", store.VerificationStopDetail{Review: "disagreed", Evidence: "new-tests"}, [3]string{"no-failing-test", "disagreed", "new-tests"}},
		"not asked modified files":   {"no-failing-test", store.VerificationStopDetail{Review: "not-asked", Evidence: "modified-files"}, [3]string{"no-failing-test", "not-asked", "modified-files"}},
		"confirmed":                  {"already-satisfied", store.VerificationStopDetail{Review: "confirmed", Evidence: "new-tests"}, [3]string{"already-satisfied", "confirmed", "new-tests"}},
		"review only":                {"no-failing-test", store.VerificationStopDetail{Review: "uncertain"}, [3]string{"no-failing-test", "uncertain", ""}},
		"unknown evidence":           {"no-failing-test", store.VerificationStopDetail{Review: "disagreed", Evidence: "made-up"}, [3]string{"no-failing-test", "", ""}},
		"evidence without review":    {"no-failing-test", store.VerificationStopDetail{Evidence: "new-tests"}, [3]string{"no-failing-test", "", ""}},
		"other decision":             {"regression", store.VerificationStopDetail{Review: "disagreed", Evidence: "new-tests"}, [3]string{"regression", "", ""}},
	} {
		t.Run(name, func(t *testing.T) {
			f, db, r := verificationClaimFixture(t)
			if _, err := f.Admin.Pool.Exec(store.VerificationStopGrant); err != nil {
				t.Fatal(err)
			}
			claim, err := db.ClaimVerification(ctx, r.ID, r.PayloadDigest)
			if err != nil {
				t.Fatal(err)
			}
			if err = db.StopVerificationWithDetail(ctx, claim, "comparison-failed", c.decision, c.detail); err != nil {
				t.Fatal(err)
			}
			if d, rv, e := record(t, f, r.ID); [3]string{d, rv, e} != c.want {
				t.Fatal("stop record", d, rv, e)
			}
		})
	}
	// The failure-record path (modified-file evidence with verification
	// repair) records the detail too.
	f, db, r := verificationClaimFixture(t)
	for _, grant := range []string{store.VerificationFailureGrant, store.VerificationStopGrant,
		`GRANT INSERT(verification_id,payload_digest,failure_digest) ON verification_refusals TO aisdlc_verifier`} {
		if _, err := f.Admin.Pool.Exec(grant); err != nil {
			t.Fatal(err)
		}
	}
	claim, err := db.ClaimVerification(ctx, r.ID, r.PayloadDigest)
	if err != nil {
		t.Fatal(err)
	}
	failure := []byte(`{"version":"ai-sdlc.verification-failure/v1","reason":"no-failing-test","summary":{}}`)
	if err = db.StopVerificationWithFailureDetail(ctx, claim, r.PayloadDigest, failure, true, store.VerificationStopDetail{Review: "disagreed", Evidence: "modified-files"}); err != nil {
		t.Fatal(err)
	}
	if d, rv, e := record(t, f, r.ID); d != "no-failing-test" || rv != "disagreed" || e != "modified-files" {
		t.Fatal("failure-record stop record", d, rv, e)
	}
	// The schema refuses a detail outside the closed sets or on another
	// decision, whoever writes it.
	for _, bad := range []string{`UPDATE verification_stops SET review='maybe'`, `UPDATE verification_stops SET evidence='made-up'`,
		`UPDATE verification_stops SET review='',evidence='new-tests'`, `UPDATE verification_stops SET decision='regression'`} {
		if _, err = f.Admin.Pool.Exec(bad+` WHERE verification_id=$1`, r.ID); err == nil {
			t.Fatal("the schema admitted", bad)
		}
	}
	// A verifier provisioned before 0079 (decision only) still records the
	// stop and its decision, without the detail.
	f, db, r = verificationClaimFixture(t)
	if _, err = f.Admin.Pool.Exec(`GRANT INSERT(verification_id,decision) ON verification_stops TO aisdlc_verifier`); err != nil {
		t.Fatal(err)
	}
	if claim, err = db.ClaimVerification(ctx, r.ID, r.PayloadDigest); err != nil {
		t.Fatal(err)
	}
	if err = db.StopVerificationWithDetail(ctx, claim, "comparison-failed", "no-failing-test", store.VerificationStopDetail{Review: "disagreed", Evidence: "new-tests"}); err != nil {
		t.Fatal(err)
	}
	if d, rv, e := record(t, f, r.ID); d != "no-failing-test" || rv != "" || e != "" {
		t.Fatal("old-grant stop record", d, rv, e)
	}
}

func TestStopDetailWarningRequiresCommittedFallback(t *testing.T) {
	for _, path := range []string{"direct", "failure"} {
		for _, tc := range []struct {
			name                    string
			grant, failCommit, warn bool
		}{
			{"both refused", false, false, false},
			{"commit rejected", true, true, false},
			{"fallback committed", true, false, true},
		} {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				f, db, r := verificationClaimFixture(t)
				if path == "failure" {
					for _, grant := range []string{store.VerificationFailureGrant,
						`GRANT INSERT(verification_id,payload_digest,failure_digest) ON verification_refusals TO aisdlc_verifier`} {
						if _, err := f.Admin.Pool.Exec(grant); err != nil {
							t.Fatal(err)
						}
					}
				}
				if tc.grant {
					if _, err := f.Admin.Pool.Exec(`GRANT INSERT(verification_id,decision) ON verification_stops TO aisdlc_verifier`); err != nil {
						t.Fatal(err)
					}
				}
				if tc.failCommit {
					if _, err := f.Admin.Pool.Exec(`CREATE FUNCTION reject_stop() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN RAISE EXCEPTION 'reject stop commit'; END$$;
 CREATE CONSTRAINT TRIGGER reject_stop AFTER INSERT ON verification_stops DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION reject_stop()`); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() {
						if _, err := f.Admin.Pool.Exec(`DROP TRIGGER reject_stop ON verification_stops; DROP FUNCTION reject_stop()`); err != nil {
							t.Error(err)
						}
					})
				}
				ctx := context.Background()
				claim, err := db.ClaimVerification(ctx, r.ID, r.PayloadDigest)
				if err != nil {
					t.Fatal(err)
				}
				const counter = "ai_sdlc_verification_stop_detail_dropped_total"
				before, _ := metrics.Default.Sample(counter, "no-failing-test")
				var buf bytes.Buffer
				defer log.SetOutput(log.Writer())
				log.SetOutput(&buf)
				detail := store.VerificationStopDetail{Review: "disagreed", Evidence: "modified-files"}
				if path == "failure" {
					failure := []byte(`{"version":"ai-sdlc.verification-failure/v1","reason":"no-failing-test","summary":{}}`)
					err = db.StopVerificationWithFailureDetail(ctx, claim, r.PayloadDigest, failure, true, detail)
				} else {
					err = db.StopVerificationWithDetail(ctx, claim, "comparison-failed", "no-failing-test", detail)
				}
				if (err != nil) != tc.failCommit || (tc.failCommit && !strings.Contains(err.Error(), "reject stop commit")) {
					t.Fatal("unexpected stop result", err)
				}
				after, _ := metrics.Default.Sample(counter, "no-failing-test")
				want := before
				if tc.warn {
					want++
				}
				if after != want {
					t.Errorf("dropped detail counter = %v, want %v", after, want)
				}
				if got := strings.Contains(buf.String(), "verification stop detail dropped verification_id="+r.ID); got != tc.warn {
					t.Fatalf("warning present = %v, want %v", got, tc.warn)
				}
			})
		}
	}
}
