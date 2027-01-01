package store

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// Issue #1747: the model call stops a model-failure observation may name are
// exactly those the newest model_stop check admits (migration 0096, widened
// by 0107 for answer-truncated, issue #1846), and a review never names the
// generation-only gateway or answer-truncated stops, which its reasons
// (migration 0093) do not admit.
func TestModelStopsMatchTheirCheckAndReviewReasons(t *testing.T) {
	raw, err := os.ReadFile("migrations/0107_model_stop_answer_truncated.sql")
	if err != nil {
		t.Fatal(err)
	}
	check := regexp.MustCompile(`CHECK \(model_stop IN \(([^)]*)\)\)`).FindStringSubmatch(string(raw))
	if check == nil {
		t.Fatal("model_stop check not found")
	}
	var admitted []string
	for _, value := range strings.Split(check[1], ",") {
		admitted = append(admitted, strings.Trim(strings.TrimSpace(value), "'"))
	}
	slices.Sort(admitted)
	stops := slices.Clone(ModelStops)
	slices.Sort(stops)
	if !slices.Equal(admitted, stops) || !slices.Contains(ModelStops, "gateway") || !slices.Contains(ModelStops, "answer-truncated") {
		t.Fatalf("check %q, ModelStops %q", admitted, stops)
	}
	if ReviewModelStopReason("gateway") != "" || ReviewModelStopReason("answer-truncated") != "" || ReviewModelStopReason("other") != "" {
		t.Fatal("review named a stop its reasons do not admit")
	}
	for _, stop := range []string{"provider", "provider-request-too-large", "provider-rate-limited", "deadline"} {
		reason := ReviewModelStopReason(stop)
		if reason != "model-"+stop || !slices.Contains(ReviewModelStopReasons, reason) || ReviewModelStop(reason) != stop {
			t.Fatal("review model stop", stop, reason)
		}
	}
}
