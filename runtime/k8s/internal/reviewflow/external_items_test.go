package reviewflow

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/execution"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/reviewresult"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

func reviewRound() []externalreview.Item {
	return []externalreview.Item{{Thread: "PRRT_a", Path: "src/A.java", Line: 3, Text: "vacuous"}, {Thread: "PRRT_b", Path: "src/A.java", Line: 9, Text: "rename"}}
}

// generatedCandidate is a captured candidate whose signed generation carries
// ref (none when nil) and which journaled declaration (none when nil).
func generatedCandidate(t *testing.T, ref *externalreview.Reference, declaration *store.ExternalReviewDeclaration) store.VerificationCandidate {
	t.Helper()
	c := execution.Command{Version: "ai-sdlc.execution-command/v1", WorkItemID: "00000000-0000-4000-8000-000000000001", Attempt: 2, ExternalReview: ref}
	payload, _ := json.Marshal(c)
	return store.VerificationCandidate{Record: store.CandidateRecord{RequestID: c.ID()}, Payload: payload, ExternalReview: declaration}
}

func roundReference(t *testing.T, items []externalreview.Item) *externalreview.Reference {
	t.Helper()
	digest, e := externalreview.FeedbackDigest(items)
	if e != nil {
		t.Fatal(e)
	}
	return &externalreview.Reference{RoundID: "external-repair-" + strings.Repeat("1", 64), PublicationID: "publication-" + strings.Repeat("2", 64), Round: 1,
		StartCandidateID: "execution-" + strings.Repeat("3", 64), ParentHeadSHA: strings.Repeat("b", 40), BaseSHA: strings.Repeat("a", 40), FeedbackSHA256: digest,
		StartTreeSHA256: strings.Repeat("4", 64), OriginalTreeSHA256: strings.Repeat("5", 64), DeadlineAt: 1}
}

// A review sees per-item context exactly for an external review repair
// candidate: the journaled items must be the ones its signed generation's
// round binds and the declaration must be canonical for them. Any other
// candidate must have journaled none, and its review assignment is unchanged.
func TestReviewItemsComeFromTheBoundDeclaration(t *testing.T) {
	items := reviewRound()
	encoded, _ := externalreview.EncodeItems(items)
	ref := roundReference(t, items)
	got, e := reviewItems(generatedCandidate(t, ref, &store.ExternalReviewDeclaration{Items: encoded, Addressed: `["PRRT_b"]`}))
	if e != nil || got == nil || !slices.Equal(got.Addressed, []string{"PRRT_b"}) || len(got.Items) != 2 {
		t.Fatal("bound declaration", got, e)
	}
	if got, e := reviewItems(generatedCandidate(t, nil, nil)); e != nil || got != nil {
		t.Fatal("ordinary candidate", got, e)
	}
	other, _ := externalreview.EncodeItems(items[:1])
	for name, c := range map[string]store.VerificationCandidate{
		"declaration without a round":   generatedCandidate(t, nil, &store.ExternalReviewDeclaration{Items: encoded, Addressed: `[]`}),
		"round without a declaration":   generatedCandidate(t, ref, nil),
		"items the round does not bind": generatedCandidate(t, ref, &store.ExternalReviewDeclaration{Items: other, Addressed: `[]`}),
		"unknown declared ID":           generatedCandidate(t, ref, &store.ExternalReviewDeclaration{Items: encoded, Addressed: `["PRRT_z"]`}),
		"non-canonical declaration":     generatedCandidate(t, ref, &store.ExternalReviewDeclaration{Items: encoded, Addressed: `["PRRT_b","PRRT_a"]`}),
		"non-canonical items":           generatedCandidate(t, ref, &store.ExternalReviewDeclaration{Items: append([]byte(" "), encoded...), Addressed: `[]`}),
	} {
		if _, e := reviewItems(c); e == nil {
			t.Fatal("review items accepted:", name)
		}
	}
	tampered := generatedCandidate(t, ref, &store.ExternalReviewDeclaration{Items: encoded, Addressed: `[]`})
	tampered.Record.RequestID = "execution-" + strings.Repeat("9", 64)
	if _, e := reviewItems(tampered); e == nil {
		t.Fatal("a payload of another generation was accepted")
	}
}

// The per-item result is read only from the provider's exact final message,
// one verdict line per declared item; any other message refuses the review.
func TestItemReviewBindsTheProviderMessage(t *testing.T) {
	items := &externalreview.ReviewItems{Items: reviewRound(), Addressed: []string{"PRRT_a", "PRRT_b"}}
	message := "Checked both.\nITEM PRRT_a: addressed\nITEM PRRT_b: not_addressed\nVERDICT: approve"
	result := reviewresult.Result{Verdict: "approve", FinalMessage: message}
	r, e := itemReview(items, result)
	digest, _ := externalreview.FeedbackDigest(items.Items)
	if e != nil || r == nil || r.FeedbackSHA256 != digest || !slices.Equal(r.Addressed, items.Addressed) || !slices.Equal(r.Approved, []string{"PRRT_a"}) {
		t.Fatal("item review", r, e)
	}
	// SCC's own digest of the same text is the provider's: accepted.
	result.FinalSHA256 = authority.Digest([]byte(message))
	if _, e := itemReview(items, result); e != nil {
		t.Fatal("bound digest refused", e)
	}
	if r, e := itemReview(nil, result); e != nil || r != nil {
		t.Fatal("ordinary review", r, e)
	}
	// A message SCC rewrote (for example redacted) after the provider
	// answered cannot decide an item.
	rewritten := result
	rewritten.FinalMessage = strings.Replace(message, "not_addressed", "addressed", 1)
	if _, e := itemReview(items, rewritten); e == nil {
		t.Fatal("a rewritten message decided items")
	}
	missing := reviewresult.Result{Verdict: "approve", FinalMessage: "ITEM PRRT_a: addressed\nVERDICT: approve"}
	if _, e := itemReview(items, missing); e == nil {
		t.Fatal("a missing item verdict was accepted")
	}
}

// An ordinary review proof keeps its exact original bytes.
func TestOrdinaryProofKeepsItsBytes(t *testing.T) {
	raw, _ := json.Marshal(Proof{Version: "ai-sdlc.independent-review-proof/v1", Verdict: "approve"})
	if strings.Contains(string(raw), "externalReview") {
		t.Fatal(string(raw))
	}
}
