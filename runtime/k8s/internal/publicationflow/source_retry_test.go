package publicationflow

import (
	"testing"
	"time"
)

// Issue #982: a forge availability failure (rate limit, 5xx) is never
// counted, so a rate-limit window cannot end queued reviewed work; other
// failures stop the request only after MaxSourceAttempts in a row spanning
// MinSourceFailureWindow, and a successful fetch forgets them.
func TestSourceFailureBound(t *testing.T) {
	id := "publication-" + "1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef"
	t.Cleanup(func() { forgetSource(id) })
	start := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	// A long rate-limit window: many availability failures, never counted.
	for i := 0; i < 1000; i++ {
		if sourceFailed(id, true, start.Add(time.Duration(i)*time.Minute)) {
			t.Fatal("an availability failure reached the bound", i)
		}
	}
	// Counted failures every 5 s (the poll interval): the count alone is not
	// enough before the window has passed.
	at := start
	for i := 1; i <= 50; i++ {
		at = start.Add(time.Duration(i) * 5 * time.Second)
		if sourceFailed(id, false, at) {
			t.Fatal("bound reached within the window", i, at.Sub(start))
		}
	}
	// Availability failures in between neither count nor reset.
	if sourceFailed(id, true, start.Add(MinSourceFailureWindow)) {
		t.Fatal("availability failure reached the bound after the window")
	}
	if !sourceFailed(id, false, start.Add(5*time.Second+MinSourceFailureWindow)) {
		t.Fatal("bound not reached after the window")
	}
	// The window alone is not enough either: fewer than MaxSourceAttempts.
	sourceFetched(id)
	for i := 1; i < MaxSourceAttempts; i++ {
		if sourceFailed(id, false, start.Add(time.Duration(i)*time.Hour)) {
			t.Fatal("a successful fetch did not reset the count", i)
		}
	}
	if !sourceFailed(id, false, start.Add(time.Duration(MaxSourceAttempts)*time.Hour)) {
		t.Fatal("bound not reached")
	}
	// The record stays bounded however many publications fail.
	for i := 0; i < 200; i++ {
		sourceFailed(string(rune('a'+i%26))+string(rune('a'+i/26)), false, start)
	}
	sourceFailures.Lock()
	n := len(sourceFailures.count)
	sourceFailures.Unlock()
	if n > 64 {
		t.Fatal("unbounded record", n)
	}
}
