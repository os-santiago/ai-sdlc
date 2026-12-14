package intake

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/forge"
)

// A transient GitHub failure (5xx or a request that did not complete) is
// retried after at most one poll interval; every other failure keeps the
// exponential backoff, and an explicit Retry-After above the forge's default
// one-minute floor is still honoured.
func TestScanDelayCapsTransientFailuresAtThePollInterval(t *testing.T) {
	// The forge sets this floor on every non-200 answer without Retry-After.
	status := func(code int) error {
		return scanFailure("snapshot-issue", &forge.APIError{Status: code, RetryAfter: time.Minute})
	}
	for _, tc := range []struct {
		name     string
		poll     int
		failures int
		err      error
		want     time.Duration
	}{
		{"complete", 30, 0, nil, 30 * time.Second},
		{"complete-long-poll", 600, 0, nil, 10 * time.Minute},
		// Observed on the beta cluster: snapshot-issue-status-5xx twice in a
		// row waited 2 minutes, then 4, while the 60 s evidence window ended.
		{"5xx-first", 30, 1, status(502), 30 * time.Second},
		{"5xx-second", 30, 2, status(503), 30 * time.Second},
		{"5xx-sixth", 30, 6, status(500), 30 * time.Second},
		{"5xx-twentieth", 60, 20, status(504), time.Minute},
		{"transport", 30, 3, scanFailure("list", forge.ErrTransport), 30 * time.Second},
		{"transport-wrapped", 45, 2, scanFailure("list", fmt.Errorf("page 2: %w", forge.ErrTransport)), 45 * time.Second},
		{"scan-bound", 30, 2, scanTimedOut{scanFailure("list", forge.ErrTransport)}, 30 * time.Second},
		// The cap never lengthens the backoff for a long poll interval.
		{"5xx-long-poll", 3600, 1, status(502), time.Minute},
		{"5xx-long-poll-later", 600, 3, status(502), 4 * time.Minute},
		// An explicit Retry-After above one minute is honoured.
		{"5xx-retry-after", 30, 1, scanFailure("list", &forge.APIError{Status: 503, RetryAfter: 5 * time.Minute}), 5 * time.Minute},
		// Not transient: unchanged exponential backoff and Retry-After floor.
		{"rate-limit", 30, 1, scanFailure("list", &forge.APIError{Status: 429, RetryAfter: 10 * time.Minute}), 10 * time.Minute},
		{"forbidden", 30, 1, status(403), time.Minute},
		{"forbidden-second", 30, 2, status(403), 2 * time.Minute},
		{"not-found", 30, 2, status(404), 2 * time.Minute},
		{"dns", 30, 2, scanFailure("list", forge.ErrDNS), 2 * time.Minute},
		{"bound", 30, 3, scanFailure("list", forge.ErrBound), 4 * time.Minute},
		{"invalid-response", 30, 1, scanFailure("list", forge.ErrInvalidResponse), time.Minute},
		{"database", 30, 2, scanFailure("record", errors.New("database unavailable")), 2 * time.Minute},
		{"exponent-cap", 30, 20, scanFailure("list", forge.ErrDNS), 32 * time.Minute},
	} {
		if got := ScanDelay(tc.poll, tc.failures, tc.err); got != tc.want {
			t.Errorf("%s: ScanDelay = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// EvidenceRefreshWait covers the scan that follows a transient failure
// failing as well and the next one completing within the scan bound.
func TestEvidenceRefreshWaitCoversTwoTransientRetries(t *testing.T) {
	for poll, want := range map[int]time.Duration{30: 150 * time.Second, 60: 210 * time.Second, 105: 5 * time.Minute, 3600: 5 * time.Minute} {
		if got := EvidenceRefreshWait(poll); got != want {
			t.Errorf("poll %d: wait %v, want %v", poll, got, want)
		}
	}
	transient := scanFailure("snapshot-issue", &forge.APIError{Status: 502, RetryAfter: time.Minute})
	for poll := 30; poll <= 105; poll++ {
		retry := ScanDelay(poll, 2, transient)
		if EvidenceRefreshWait(poll) < 2*retry+scanBound {
			t.Fatalf("poll %d: wait %v does not cover two retries of %v and a scan", poll, EvidenceRefreshWait(poll), retry)
		}
	}
	for poll := 30; poll <= 3600; poll += 15 {
		if EvidenceRefreshWait(poll) > MaxEvidenceRefreshWait {
			t.Fatalf("poll %d: wait above its cap", poll)
		}
	}
}

// The cursor persists the capped retry: consecutive 5xx scans stay due within
// one poll interval and still count their failures; a complete scan clears them.
func TestTransientScanFailuresPersistAPollIntervalRetry(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	f.source.failure = &forge.APIError{Status: 502, RetryAfter: time.Minute}
	for want := 1; want <= 3; want++ {
		if want > 1 {
			f.due(t)
		}
		before := time.Now()
		_, err := f.poller.PollOnce(ctx, time.Now())
		if failures, delay, ok := ScanBackoff(err); !ok || failures != want || delay != 30*time.Second {
			t.Fatalf("scan %d: failures=%d delay=%v ok=%v (%v)", want, failures, delay, ok, err)
		}
		var watermark sql.NullTime
		var next time.Time
		var failures int
		if err := f.admin.Pool.QueryRow(`SELECT watermark,next_poll,failures FROM intake_cursors`).Scan(&watermark, &next, &failures); err != nil {
			t.Fatal(err)
		}
		if watermark.Valid || failures != want || next.Before(before.Add(25*time.Second)) || next.After(time.Now().Add(31*time.Second)) {
			t.Fatalf("scan %d: watermark=%v failures=%d next in %v", want, watermark, failures, time.Until(next))
		}
	}
	f.due(t)
	f.source.failure = nil
	if _, err := f.poller.PollOnce(ctx, time.Now()); err != nil {
		t.Fatal("complete scan failed", err)
	}
	var failures int
	var watermark sql.NullTime
	if err := f.admin.Pool.QueryRow(`SELECT watermark,failures FROM intake_cursors`).Scan(&watermark, &failures); err != nil || failures != 0 || !watermark.Valid {
		t.Fatal("complete scan kept the backoff", failures, watermark, err)
	}
}
