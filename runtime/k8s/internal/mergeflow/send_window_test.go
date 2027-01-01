package mergeflow

import (
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergewriter"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// Issue #1761: after a write fence passes, one forge write of the merge
// writer and the record of its outcome end within store.FeedbackSendWindow,
// so repository quiescence still counts the supersession intent or branch
// deletion until its outcome is recorded. A configured finish bound never
// stretches the record past SupersessionFinishTimeout.
func TestOneFencedWriteAndItsRecordFitTheSendWindow(t *testing.T) {
	if mergewriter.RequestTimeout+SupersessionFinishTimeout >= store.FeedbackSendWindow {
		t.Fatal("a fenced merge writer write and its record outlast the send window", mergewriter.RequestTimeout, SupersessionFinishTimeout, store.FeedbackSendWindow)
	}
	for configured, want := range map[time.Duration]time.Duration{
		0: SupersessionFinishTimeout, -time.Second: SupersessionFinishTimeout, 300 * time.Millisecond: 300 * time.Millisecond,
		SupersessionFinishTimeout: SupersessionFinishTimeout, time.Hour: SupersessionFinishTimeout,
	} {
		if got := (Runtime{StrandingFinishTimeout: configured}).finishBound(); got != want {
			t.Fatal("finish bound", configured, got, want)
		}
	}
}
