package store

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

// handoff records the verifier's repair hand-off outcome for verification
// (migration 0049), as the bootstrap owner.
func (f stopFixture) handoff(item, verification, outcome string) {
	payload, digest := "NULL", "NULL"
	if outcome == "forwarded" {
		payload, digest = `'\x01'`, "'"+stopDigest("forwarded", verification)+"'"
	}
	f.seed(fmt.Sprintf(`INSERT INTO verification_repair_handoffs(verification_id,work_item_uuid,outcome,payload,payload_digest) VALUES('%s','%s','%s',%s,%s)`,
		verification, item, outcome, payload, digest))
}

// failure records verification's failure record (migration 0048).
func (f stopFixture) failure(verification, record string) {
	f.seed(fmt.Sprintf(`INSERT INTO verification_failures(verification_id,payload_digest,reason,summary,summary_digest)
 VALUES('%s','%s','candidate-failed',convert_to('%s','UTF8'),encode(sha256(convert_to('%s','UTF8')),'hex'))`, verification, stopDigest(verification), record, record))
}

// Issue #1552, repair-refused: a refused verification repair child ends the
// lane at terminal-rejection. No repair can follow it, so it is reported
// after the short settle (StopFeedbackGenerationSettle), not after the
// 30-minute verification settle, and before the original request expires.
func TestStopFeedbackReportsARefusedRepairChildAfterTheShortSettle(t *testing.T) {
	f := newStopFixture(t)
	refusedChild := func(issue int, minutes float64) string {
		f.issue(issue, 2, true)
		item := f.workItem(issue, "failed")
		first := f.execution(item, 1, "candidate-captured", 0, minutes+40)
		firstVerification := f.verification(first, "comparison-failed", minutes+30)
		child := f.execution(item, 2, "candidate-captured", 0, minutes+5)
		f.repairOf(item, firstVerification, first, child)
		childVerification := f.verification(child, "comparison-failed", minutes)
		f.handoff(item, firstVerification, "forwarded")
		f.handoff(item, childVerification, "terminal-rejection")
		return item
	}
	settled := refusedChild(1, 10)
	settling := refusedChild(2, 3)
	cs := f.candidates()
	got, ok := candidateFor(cs, settled)
	if !ok || got.Stage != StopStageVerification || got.Attempt != 2 || got.VerificationReason != "comparison-failed" {
		t.Fatalf("refused repair child 10 minutes ago: %+v %v", got, ok)
	}
	if _, ok := candidateFor(cs, settling); ok {
		t.Fatal("a refused repair child was reported before the short settle")
	}
	if recorded, err := f.sender.RecordStopFeedback(context.Background(), asFeedback(got, "verification-refused")); err != nil || !recorded {
		t.Fatal("record", recorded, err)
	}
}

// Issue #1552, terminal-rejection on an original attempt: the verifier
// recorded a terminal repair hand-off outcome (here not-authorized and
// exhausted) for the first refusal. The stop is reported after the short
// settle although the original request has not expired; a forwarded
// hand-off whose repair is not recorded yet is still not terminal.
func TestStopFeedbackReportsATerminalHandoffOutcomeWithoutWaitingForExpiry(t *testing.T) {
	f := newStopFixture(t)
	refused := func(issue int, outcome string) string {
		f.issue(issue, 2, true)
		item := f.workItem(issue, "failed")
		candidate := f.execution(item, 1, "candidate-captured", 0, 20)
		verification := f.verification(candidate, "comparison-failed", 10)
		if outcome != "" {
			f.handoff(item, verification, outcome)
		}
		return item
	}
	notAuthorized := refused(1, "not-authorized")
	exhausted := refused(2, "exhausted")
	forwarded := refused(3, "forwarded")
	undecided := refused(4, "")
	cs := f.candidates()
	for name, item := range map[string]string{"not-authorized": notAuthorized, "exhausted": exhausted} {
		if c, ok := candidateFor(cs, item); !ok || c.Stage != StopStageVerification || c.Attempt != 1 {
			t.Fatalf("%s: %+v %v", name, c, ok)
		}
	}
	for name, item := range map[string]string{"forwarded": forwarded, "undecided": undecided} {
		if _, ok := candidateFor(cs, item); ok {
			t.Fatal(name, "reported while a repair can still follow")
		}
	}
}

// Issue #1552, the observed relabel: the first lane's generation stop was
// sent; the relabeled issue's second lane ended at a terminal verification
// refusal. The second lane's stop is a new candidate, is recorded and is
// begun with its own identity, while the first lane's row stays sent and
// is no longer current.
func TestStopFeedbackReportsTheSecondLaneAfterARelabel(t *testing.T) {
	f := newStopFixture(t)
	ctx := context.Background()
	f.issue(12, 1, true)
	first := f.workItem(12, "running")
	f.seed(fmt.Sprintf(`UPDATE work_items SET created_at=%s WHERE uuid='%s'`, minutesAgo(70), first))
	f.execution(first, 1, "uncertain", 1, 60)
	c, ok := candidateFor(f.candidates(), first)
	if !ok {
		t.Fatal("first lane candidate missing")
	}
	fb := asFeedback(c, "generation-stopped")
	if recorded, err := f.sender.RecordStopFeedback(ctx, fb); err != nil || !recorded {
		t.Fatal(recorded, err)
	}
	row, ok, err := f.sender.BeginStopFeedback(ctx, f.repository)
	if err != nil || !ok || row.WorkItem != first {
		t.Fatal("begin", row, ok, err)
	}
	if err := f.sender.FinishStopFeedback(ctx, row, "sent", 101); err != nil {
		t.Fatal(err)
	}
	// The relabel: a new intake revision, planned into a second lane whose
	// repair child was refused.
	f.issue(12, 2, true)
	second := f.workItem(12, "failed")
	f.seed(fmt.Sprintf(`UPDATE work_items SET created_at=%s WHERE uuid='%s'`, minutesAgo(45), second))
	parent := f.execution(second, 1, "candidate-captured", 0, 40)
	parentVerification := f.verification(parent, "comparison-failed", 30)
	child := f.execution(second, 2, "candidate-captured", 0, 20)
	f.repairOf(second, parentVerification, parent, child)
	childVerification := f.verification(child, "comparison-failed", 10)
	f.handoff(second, parentVerification, "forwarded")
	f.handoff(second, childVerification, "terminal-rejection")
	f.failure(childVerification, `{"summary":{"failingTests":["org.acme.GreetingResourceTest#testHelloEndpoint"],"compilerErrors":[],"failureMessages":[{"test":"org.acme.GreetingResourceTest#testHelloEndpoint","message":"Failed to start quarkus"}],"missingDependencies":false,"truncated":false}}`)

	cs := issueCandidates(f.candidates(), 12)
	if len(cs) != 1 || cs[0].WorkItem != second || cs[0].Attempt != 2 || cs[0].IntakeGeneration != 2 || cs[0].Stage != StopStageVerification {
		t.Fatalf("second lane candidates: %+v", cs)
	}
	if live, err := f.sender.StopFeedbackLive(ctx, row); err != nil || live {
		t.Fatal("the first lane's row is still live", live, err)
	}
	if recorded, err := f.sender.RecordStopFeedback(ctx, asFeedback(cs[0], "verification-refused")); err != nil || !recorded {
		t.Fatal("second lane not recorded", recorded, err)
	}
	next, ok, err := f.sender.BeginStopFeedback(ctx, f.repository)
	if err != nil || !ok || next.WorkItem != second || next.Attempt != 2 || next.IntakeGeneration != 2 || next.Stop != "verification-refused" {
		t.Fatal("begin second lane", next, ok, err)
	}
	if live, err := f.sender.StopFeedbackLive(ctx, next); err != nil || !live {
		t.Fatal("second lane fence", live, err)
	}
	// Its comment reads the refused child's failure summary, not the
	// parent's, and the first lane (a generation stop) reads none.
	record, err := f.sender.StopFeedbackFailureSummary(ctx, next)
	if err != nil || len(record) == 0 || !strings.Contains(string(record), "Failed to start quarkus") {
		t.Fatal("summary", string(record), err)
	}
	if none, err := f.sender.StopFeedbackFailureSummary(ctx, row); err != nil || none != nil {
		t.Fatal("generation stop summary", none, err)
	}
	if f.stopState(12, first) != "sent" {
		t.Fatal("first lane row changed", f.stopState(12, first))
	}
}

// The release manager reads only the hand-off's verification and outcome
// and a failed verification's summary (0088 and its grants), never a
// hand-off payload, a record's digests, or the summary of a verification
// that did not fail.
func TestStopFeedbackTerminalReadsAreNarrow(t *testing.T) {
	f := newStopFixture(t)
	ctx := context.Background()
	f.issue(1, 1, true)
	item := f.workItem(1, "running")
	candidate := f.execution(item, 1, "candidate-captured", 0, 20)
	verification := f.verification(candidate, "comparison-failed", 10)
	f.failure(verification, `{"summary":{}}`)
	var n int
	if err := f.sender.Pool.QueryRow(`SELECT count(*) FROM verification_failures WHERE verification_id=$1`, verification).Scan(&n); err != nil || n != 1 {
		t.Fatal("release manager cannot read a failed verification's summary", n, err)
	}
	for _, q := range []string{`SELECT payload_digest FROM verification_failures LIMIT 1`, `SELECT summary_digest FROM verification_failures LIMIT 1`,
		`SELECT payload FROM verification_repair_handoffs LIMIT 1`, `SELECT payload_digest FROM verification_repair_handoffs LIMIT 1`} {
		if _, err := f.sender.Pool.Exec(q); err == nil {
			t.Fatal("release manager read a column it is not granted:", q)
		}
	}
	if _, err := f.recorder.Pool.Exec(`SELECT summary FROM verification_failures LIMIT 1`); err == nil {
		t.Fatal("admission controller read failure summaries")
	}
	// A record whose verification is not a refused comparison is invisible.
	f.seed(fmt.Sprintf(`UPDATE verification_requests SET reason='uncertain' WHERE id='%s'`, verification))
	if err := f.sender.Pool.QueryRow(`SELECT count(*) FROM verification_failures WHERE verification_id=$1`, verification).Scan(&n); err != nil || n != 0 {
		t.Fatal("release manager read the summary of a verification that was not refused", n, err)
	}
	row := StopFeedback{Repository: f.repository, IssueNumber: 1, WorkItem: item, Attempt: 1, IntakeGeneration: 1, Stage: StopStageVerification,
		Stop: "verification-refused", StoppedAt: time.Now()}
	if record, err := f.sender.StopFeedbackFailureSummary(ctx, row); err != nil || record != nil {
		t.Fatal("summary of an uncertain verification", string(record), err)
	}
	row.WorkItem = "not-a-uuid"
	if _, err := f.sender.StopFeedbackFailureSummary(ctx, row); err == nil {
		t.Fatal("invalid row accepted")
	}
}
