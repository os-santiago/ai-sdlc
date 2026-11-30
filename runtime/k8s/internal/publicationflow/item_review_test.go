package publicationflow

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
)

// A publication carries an external review reference only with a passed
// review whose per-item section reviews that reference's round; every other
// publication's proof has no such section.
func TestMatchItemReviewFollowsTheReference(t *testing.T) {
	digest := strings.Repeat("1", 64)
	ref := &externalreview.Reference{FeedbackSHA256: digest}
	proof := func(section any) []byte {
		p := map[string]any{"version": "ai-sdlc.independent-review-proof/v1", "verdict": "approve"}
		if section != nil {
			p["externalReview"] = section
		}
		raw, _ := json.Marshal(p)
		return raw
	}
	good := externalreview.ItemReview{FeedbackSHA256: digest, Addressed: []string{"PRRT_a", "PRRT_b"}, Approved: []string{"PRRT_b"}}
	if matchItemReview(ref, proof(good)) != nil || matchItemReview(nil, proof(nil)) != nil {
		t.Fatal("matching proofs refused")
	}
	for name, c := range map[string]struct {
		ref   *externalreview.Reference
		proof []byte
	}{
		"external without section":  {ref, proof(nil)},
		"section without reference": {nil, proof(good)},
		"another round":             {ref, proof(externalreview.ItemReview{FeedbackSHA256: strings.Repeat("2", 64), Addressed: []string{}, Approved: []string{}})},
		"approved not declared":     {ref, proof(externalreview.ItemReview{FeedbackSHA256: digest, Addressed: []string{"PRRT_a"}, Approved: []string{"PRRT_b"}})},
		"repeated declared":         {ref, proof(externalreview.ItemReview{FeedbackSHA256: digest, Addressed: []string{"PRRT_a", "PRRT_a"}, Approved: []string{}})},
		"malformed ID":              {ref, proof(externalreview.ItemReview{FeedbackSHA256: digest, Addressed: []string{"x"}, Approved: []string{}})},
		"unknown field":             {ref, []byte(`{"version":"ai-sdlc.independent-review-proof/v1","externalReview":{"feedbackSHA256":"` + digest + `","addressed":[],"approved":[],"extra":1}}`)},
	} {
		if matchItemReview(c.ref, c.proof) == nil {
			t.Fatal("proof accepted:", name)
		}
	}
}
