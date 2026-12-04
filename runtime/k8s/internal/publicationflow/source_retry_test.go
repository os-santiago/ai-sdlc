package publicationflow

import "testing"

// Only consecutive source failures count toward MaxSourceAttempts: a
// successful fetch, or a terminal refusal, forgets the count (#982).
func TestSourceFailuresCountOnlyInARow(t *testing.T) {
	id := "publication-" + "1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef"
	t.Cleanup(func() { forgetSource(id) })
	for i := 1; i < MaxSourceAttempts; i++ {
		if sourceFailed(id) {
			t.Fatal("bound reached early", i)
		}
	}
	sourceFetched(id)
	for i := 1; i < MaxSourceAttempts; i++ {
		if sourceFailed(id) {
			t.Fatal("a successful fetch did not reset the count", i)
		}
	}
	if !sourceFailed(id) {
		t.Fatal("bound not reached")
	}
	// The count stays bounded however many publications fail.
	for i := 0; i < 200; i++ {
		sourceFailed(string(rune('a'+i%26)) + string(rune('a'+i/26)))
	}
	sourceFailures.Lock()
	n := len(sourceFailures.count)
	sourceFailures.Unlock()
	if n > 64 {
		t.Fatal("unbounded count", n)
	}
}
