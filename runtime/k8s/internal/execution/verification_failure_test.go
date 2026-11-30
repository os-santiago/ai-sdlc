package execution

import (
	"context"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// A failure record is written only with the refusal, under the live claim,
// for the request's own signed payload digest; it is immutable, its digest is
// enforced by the database, and a reader gets it only for the same binding.
func TestVerificationFailureIsRecordedWithTheRefusalAndBound(t *testing.T) {
	f, db, r := verificationClaimFixture(t)
	ctx := context.Background()
	// The verifier's grant, as role provisioning gives it.
	if _, err := f.Admin.Pool.Exec(`GRANT SELECT,INSERT(verification_id,payload_digest,reason,summary,summary_digest) ON verification_failures TO aisdlc_verifier`); err != nil {
		t.Fatal(err)
	}
	record := []byte(`{"version":"ai-sdlc.verification-failure/v1","summary":{"failingTests":["a.B.c"]}}`)
	c, err := db.ClaimVerification(ctx, r.ID, r.PayloadDigest)
	if err != nil {
		t.Fatal(err)
	}
	count := func() (n int) {
		if f.Admin.Pool.QueryRow(`SELECT count(*) FROM verification_failures`).Scan(&n) != nil {
			t.Fatal("count")
		}
		return n
	}
	state := func() (s string) {
		if f.Admin.Pool.QueryRow(`SELECT state||':'||reason FROM verification_requests WHERE id=$1`, r.ID).Scan(&s) != nil {
			t.Fatal("state")
		}
		return s
	}
	// Another payload digest, a stale token or an oversized record writes
	// nothing and leaves the claim as it was.
	if db.StopVerificationWithFailure(ctx, c, strings.Repeat("0", 64), record) == nil {
		t.Fatal("another payload digest recorded")
	}
	stale := c
	stale.Token = store.NewID()
	if db.StopVerificationWithFailure(ctx, stale, r.PayloadDigest, record) == nil {
		t.Fatal("a stale claim recorded")
	}
	if db.StopVerificationWithFailure(ctx, c, r.PayloadDigest, make([]byte, store.MaxVerificationFailureBytes+1)) == nil {
		t.Fatal("an oversized record recorded")
	}
	if count() != 0 || state() != "claimed:" {
		t.Fatal("a refused record changed the journal", count(), state())
	}
	// The record is refused by the database itself when its digest lies.
	if _, err = f.Admin.Pool.Exec(`INSERT INTO verification_failures(verification_id,payload_digest,reason,summary,summary_digest) VALUES($1,$2,'candidate-failed',$3,$4)`, r.ID, r.PayloadDigest, record, strings.Repeat("a", 64)); err == nil {
		t.Fatal("a wrong summary digest was stored")
	}
	if err = db.StopVerificationWithFailure(ctx, c, r.PayloadDigest, record); err != nil {
		t.Fatal(err)
	}
	if count() != 1 || state() != "failed:comparison-failed" {
		t.Fatal("refusal and record not committed together", count(), state())
	}
	got, digest, err := db.ReadVerificationFailure(ctx, r.ID, r.PayloadDigest)
	if err != nil || string(got) != string(record) || digest != authority.Digest(record) {
		t.Fatal("record not read back", string(got), err)
	}
	if _, _, err = db.ReadVerificationFailure(ctx, r.ID, strings.Repeat("0", 64)); err == nil {
		t.Fatal("a record was read for another payload digest")
	}
	// Immutable: the verifier can neither rewrite nor remove it, and a
	// second refusal of the same verification cannot add another.
	if _, err = db.Pool.ExecContext(ctx, `UPDATE verification_failures SET summary='{}'::bytea`); err == nil {
		t.Fatal("the verifier rewrote a record")
	}
	if _, err = db.Pool.ExecContext(ctx, `DELETE FROM verification_failures`); err == nil {
		t.Fatal("the verifier removed a record")
	}
	if db.StopVerificationWithFailure(ctx, c, r.PayloadDigest, record) == nil || count() != 1 {
		t.Fatal("a stopped verification recorded again")
	}
}
