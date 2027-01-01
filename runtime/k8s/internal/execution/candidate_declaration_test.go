package execution

import (
	"context"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// Only an external review repair child records a declaration: the store
// refuses one for any other candidate, and the candidate then captures
// without one, its columns empty.
func TestCandidateDeclarationOnlyForExternalChildren(t *testing.T) {
	f, l, _, raw := candidateFixture(t)
	declaration := &store.ExternalReviewDeclaration{Items: []byte(`[{"thread":"PRRT_a","path":"a","text":"x"}]`), Addressed: `["PRRT_a"]`}
	if _, err := l.db.CaptureLifecycleCandidateDeclared(context.Background(), l.durable, l.model.scope.AllocationID, raw, candidateDelta(t, l, raw), declaration); err == nil {
		t.Fatal("a declaration was recorded for an ordinary candidate")
	}
	record, err := l.CaptureCandidate(context.Background(), raw)
	if err != nil {
		t.Fatal(err)
	}
	if f.Count(t, `SELECT count(*) FROM execution_candidates WHERE request_id='`+record.RequestID+`' AND external_review_items IS NULL AND external_review_addressed IS NULL`) != 1 {
		t.Fatal("an ordinary candidate recorded a declaration")
	}
}

// CaptureDeclaredForTest calls the store's declared capture for l's live
// lifecycle with a delta of exported against the original source, bypassing
// the lifecycle's own declaration, so tests can offer the store a wrong one.
func CaptureDeclaredForTest(t *testing.T, l *Lifecycle, exported []byte, declaration *store.ExternalReviewDeclaration) error {
	t.Helper()
	_, err := l.db.CaptureLifecycleCandidateDeclared(context.Background(), l.durable, l.model.scope.AllocationID, exported, candidateDelta(t, l, exported), declaration)
	return err
}
