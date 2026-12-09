package intake

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/forge"
)

// An operator's reset makes a backed-off cursor due now, clears its failure
// count and journals who and why with the backoff it replaced; a repeat
// records nothing (#1108).
func TestResetBackoffMakesTheCursorDueAndJournalsIt(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	if _, err := f.admin.Pool.ExecContext(ctx, `TRUNCATE intake_backoff_resets`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.poller.ResetBackoff(ctx, "operator", "before any scan"); !errors.Is(err, ErrNoCursor) {
		t.Fatal("reset without a cursor", err)
	}
	// A node without egress: the scan fails and backs off.
	f.source.failure = forge.ErrDNS
	_, err := f.poller.PollOnce(ctx, time.Now())
	if ScanStep(err) != "list-dns" {
		t.Fatal("dns failure named", ScanStep(err))
	}
	if failures, delay, ok := ScanBackoff(err); !ok || failures != 1 || delay != time.Minute {
		t.Fatal("persisted backoff not reported", failures, delay, ok)
	}
	// While the cursor backs off, a poll scans nothing and says so.
	if n, scanned, err := f.poller.Poll(ctx, time.Now()); err != nil || scanned || n != 0 {
		t.Fatal("backed-off poll scanned", n, scanned, err)
	}
	var failures int
	var next time.Time
	if err := f.admin.Pool.QueryRow(`SELECT failures,next_poll FROM intake_cursors`).Scan(&failures, &next); err != nil || failures != 1 || !next.After(time.Now()) {
		t.Fatal("no backoff", failures, next, err)
	}
	// Invalid actor or note never reaches the journal.
	for _, bad := range [][2]string{{"", "why"}, {"-op", "why"}, {"operator", ""}, {"operator", "line\nbreak"}} {
		if _, err := f.poller.ResetBackoff(ctx, bad[0], bad[1]); !errors.Is(err, ErrResetRefused) {
			t.Fatal("invalid reset admitted", bad, err)
		}
	}
	var reset BackoffReset
	// A scan holding the lease is not overwritten.
	if _, err := f.admin.Pool.ExecContext(ctx, `UPDATE intake_cursors SET lease_token=gen_random_uuid(),lease_until=now()+interval '1 minute'`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.poller.ResetBackoff(ctx, "operator", "egress restored"); !errors.Is(err, ErrScanInProgress) {
		t.Fatal("leased cursor reset", err)
	}
	if _, err := f.admin.Pool.ExecContext(ctx, `UPDATE intake_cursors SET lease_token=NULL,lease_until=NULL`); err != nil {
		t.Fatal(err)
	}
	reset, err = f.poller.ResetBackoff(ctx, "operator", "egress restored: podman network reload")
	if err != nil || !reset.Recorded || reset.FailuresBefore != 1 || !reset.NextPollBefore.Equal(next.UTC()) || reset.ResetAt.IsZero() || reset.Repository != "example/project" || reset.ConfigDigest != f.poller.Config.Digest() {
		t.Fatalf("reset %+v %v", reset, err)
	}
	var due bool
	if err := f.admin.Pool.QueryRow(`SELECT failures,next_poll<=now() FROM intake_cursors`).Scan(&failures, &due); err != nil || failures != 0 || !due {
		t.Fatal("cursor not due", failures, due, err)
	}
	var rows int
	var actor, note string
	if err := f.admin.Pool.QueryRow(`SELECT count(*),max(actor),max(note) FROM intake_backoff_resets WHERE failures_before=1`).Scan(&rows, &actor, &note); err != nil || rows != 1 || actor != "operator" || note != "egress restored: podman network reload" {
		t.Fatal("reset not journaled", rows, actor, note, err)
	}
	// Idempotent: a due cursor without failures is not reset again.
	again, err := f.poller.ResetBackoff(ctx, "operator", "again")
	if err != nil || again.Recorded || !again.ResetAt.IsZero() {
		t.Fatalf("repeat %+v %v", again, err)
	}
	if err := f.admin.Pool.QueryRow(`SELECT count(*) FROM intake_backoff_resets`).Scan(&rows); err != nil || rows != 1 {
		t.Fatal("repeat journaled", rows, err)
	}
	// The next scan is an ordinary scan.
	f.source.failure = nil
	if n, scanned, err := f.poller.Poll(ctx, time.Now()); err != nil || !scanned || n != 1 {
		t.Fatal("scan after reset", n, scanned, err)
	}
	// The intake may not rewrite or remove a reset.
	for _, statement := range []string{`UPDATE intake_backoff_resets SET note='rewritten'`, `DELETE FROM intake_backoff_resets`} {
		if _, err := f.poller.DB.Pool.ExecContext(ctx, statement); err == nil {
			t.Fatal("intake changed a reset", statement)
		}
	}
	// The bootstrap identity is refused, like for a scan.
	f.poller.DB = f.admin
	if _, err := f.poller.ResetBackoff(ctx, "operator", "as admin"); !errors.Is(err, ErrResetRefused) {
		t.Fatal("bootstrap identity reset", err)
	}
}
