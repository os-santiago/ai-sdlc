package execution

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelbroker"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// Issue #1856: a review whose model answer the response policy refused stops
// with the rule that refused it (response-policy-<rule>, migration 0109)
// instead of a bare uncertain, and the delivery result names it for the stop
// line. The refusal itself is unchanged: the same answers stop the review,
// nothing more reaches the worker, and only a format refusal is re-asked.
func TestReviewResponsePolicyStopNamesTheRule(t *testing.T) {
	const bold = "Checked.\n**VERDICT: approve**"
	for _, tc := range []struct {
		name        string
		reask       bool
		steps       int
		answers     []reaskAnswer
		bodies      int
		rule, first string
	}{
		{name: "verdict-last-line", steps: 3, answers: []reaskAnswer{{content: bold}}, bodies: 2, rule: "verdict-last-line"},
		{name: "verdict-marker-count", steps: 3, answers: []reaskAnswer{{content: "Let me read the tests next."}}, bodies: 2, rule: "verdict-marker-count"},
		{name: "tool-outside-surface", reask: true, steps: 3, answers: []reaskAnswer{{tool: "run_shell"}}, bodies: 2, rule: "tool-outside-surface"},
		{name: "tool-count", reask: true, steps: 8, answers: []reaskAnswer{{tool: "read_file", calls: 5}}, bodies: 2, rule: "tool-count"},
		{name: "tool-text", reask: true, steps: 3, answers: []reaskAnswer{{tool: "read_file", toolText: "My verdict: after this read."}}, bodies: 2, rule: "tool-text"},
		{name: "served-model", reask: true, steps: 3, answers: []reaskAnswer{{content: "Checked.\nVERDICT: approve", model: "other-model"}}, bodies: 2, rule: "served-model"},
		{name: "finish-reason", reask: true, steps: 3, answers: []reaskAnswer{{content: "Checked.", finish: "length"}}, bodies: 2, rule: "finish-reason"},
		// A re-ask names the rule that refused the re-asked answer, and the
		// first answer's rule apart.
		{name: "reask-still-invalid", reask: true, steps: 3, answers: []reaskAnswer{{content: bold}, {content: "Checked.\n```\nVERDICT: approve"}}, bodies: 3, rule: "verdict-fence", first: "verdict-last-line"},
		{name: "reask-tools-outside", reask: true, steps: 3, answers: []reaskAnswer{{content: bold}, {tool: "write_file"}}, bodies: 3, rule: "tool-outside-surface", first: "verdict-last-line"},
		{name: "reask-approval", reask: true, steps: 3, answers: []reaskAnswer{{content: "Checked.\nVERDICT: request changes"}, {content: "Checked.\nVERDICT: approve"}}, bodies: 3, rule: "reask-approval", first: "verdict-last-line"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newReaskHarness(t, tc.reask, tc.steps, tc.answers, 0)
			result, err := h.deliver(t, 2)
			bodies, _, replies := h.captured()
			if err == nil || result.FailureStage != "response-policy" || result.HandoffConfirmed || len(bodies) != tc.bodies || len(replies) != 1 {
				t.Fatal("refused answer not stopped", result, err, len(bodies), len(replies))
			}
			if result.Refusal != tc.rule || result.FirstRefusal != tc.first {
				t.Fatalf("refusal %q first %q, want %q %q", result.Refusal, result.FirstRefusal, tc.rule, tc.first)
			}
			if reason := h.reason(t); reason != "response-policy-"+tc.rule || store.ReviewResponsePolicyRefusal(reason) != tc.rule {
				t.Fatal("stop reason", reason)
			}
		})
	}
}

// A verdict on the first turn names verdict-on-first-turn, without a re-ask.
func TestReviewFirstTurnVerdictNamesItsRule(t *testing.T) {
	h := newReaskHarness(t, true, 3, nil, 0)
	served := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		served++
		body, _ := json.Marshal(map[string]any{"model": "review-model", "choices": []any{map[string]any{"index": 0, "finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "Checked.\nVERDICT: approve"}}}})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	defer server.Close()
	provider, e := modelbroker.NewProvider(modelbroker.ProviderConfig{Endpoint: server.URL + "/v1/chat/completions", BearerToken: strings.Repeat("x", 48), AllowLoopbackHTTP: true})
	if e != nil {
		t.Fatal(e)
	}
	h.d.Provider = provider
	result, err := h.d.DeliverReview(context.Background(), h.c, h.profile, h.request(1))
	if err == nil || result.FailureStage != "response-policy" || served != 1 || result.Refusal != modelbroker.RefusalVerdictOnFirstTurn || result.FirstRefusal != "" {
		t.Fatal("turn-1 verdict", result, err, served)
	}
	if reason := h.reason(t); reason != "response-policy-verdict-on-first-turn" {
		t.Fatal("stop reason", reason)
	}
}

// Other outcomes name no refusal: a delivered turn, a step-budget stop (its
// own reason) and a stop at another stage after a refused answer (the
// re-ask's authority), which stays uncertain.
func TestReviewRefusalIsOnlyForResponsePolicyStops(t *testing.T) {
	t.Run("delivered", func(t *testing.T) {
		h := newReaskHarness(t, true, 3, []reaskAnswer{{content: "Checked.\nVERDICT: request_changes"}}, 0)
		result, err := h.deliver(t, 2)
		if err != nil || !result.HandoffConfirmed || result.Refusal != "" || result.FirstRefusal != "" {
			t.Fatal("delivered", result, err)
		}
	})
	t.Run("budget", func(t *testing.T) {
		h := newReaskHarness(t, false, 2, []reaskAnswer{{tool: "read_file"}}, 0)
		result, err := h.deliver(t, 2)
		if err == nil || result.FailureStage != modelbroker.ReviewBudgetExhausted || result.Refusal != "" {
			t.Fatal("budget", result, err)
		}
		if reason := h.reason(t); reason != "review-budget-exhausted" {
			t.Fatal("stop reason", reason)
		}
	})
	t.Run("authority", func(t *testing.T) {
		h := newReaskHarness(t, true, 3, []reaskAnswer{{content: "Checked.\n**VERDICT: approve**"}}, 1)
		result, err := h.deliver(t, 2)
		if err == nil || result.FailureStage == "response-policy" || result.Refusal != "" || result.FirstRefusal != "" {
			t.Fatal("authority", result, err)
		}
		// The first answer was refused (verdict-last-line), but the review
		// stopped at the re-ask's authority, so its reason is uncertain.
		if reason := h.reason(t); reason != "uncertain" {
			t.Fatal("stop reason", reason)
		}
	})
}

// A schema without migration 0109 refuses the named reason; the broker then
// stops the review as uncertain, exactly as before, and still reports the
// rule for the stop line.
func TestReviewResponsePolicyStopWithoutMigrationIsUncertain(t *testing.T) {
	h := newReaskHarness(t, false, 3, []reaskAnswer{{content: "Checked.\n**VERDICT: approve**"}}, 0)
	// The package's tests share one database: restore the current reason
	// check (0109's) when this test ends, so later tests still see it.
	var current string
	if err := h.f.Admin.Pool.QueryRow(`SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='review_runs_reason_check' AND conrelid='review_runs'::regclass`).Scan(&current); err != nil || !strings.Contains(current, "response-policy-observation-encoding") {
		t.Fatal("current reason check", current, err)
	}
	t.Cleanup(func() {
		if _, err := h.f.Admin.Pool.Exec(`ALTER TABLE review_runs DROP CONSTRAINT review_runs_reason_check; ALTER TABLE review_runs ADD CONSTRAINT review_runs_reason_check ` + current); err != nil {
			t.Error("restore reason check", err)
		}
	})
	if _, err := h.f.Admin.Pool.Exec(`ALTER TABLE review_runs DROP CONSTRAINT review_runs_reason_check;
ALTER TABLE review_runs ADD CONSTRAINT review_runs_reason_check CHECK(reason IN ('','expired','revoked','uncertain','rejected','request-changes','review-budget-exhausted','criterion-conflict','model-provider','model-provider-request-too-large','model-provider-rate-limited','model-deadline'))`); err != nil {
		t.Fatal(err)
	}
	result, err := h.deliver(t, 2)
	if err == nil || result.FailureStage != "response-policy" || result.Refusal != "verdict-last-line" {
		t.Fatal("refusal", result, err)
	}
	if reason := h.reason(t); reason != "uncertain" {
		t.Fatal("stop reason", reason)
	}
}

// The store admits exactly the closed set: StopReview refuses any other
// response-policy reason before writing, and the reason check refuses it too.
func TestReviewResponsePolicyReasonsAreClosed(t *testing.T) {
	h := newReaskHarness(t, false, 3, nil, 0)
	for _, reason := range []string{"response-policy-", "response-policy-free text", "response-policy", "response-policy-VERDICT"} {
		if h.db.StopReview(context.Background(), h.c, reason) == nil {
			t.Fatal("StopReview admitted", reason)
		}
	}
	var state string
	if h.f.Admin.Pool.QueryRow(`SELECT state FROM review_runs WHERE id=$1`, h.run.ID).Scan(&state) != nil || state != "claimed" {
		t.Fatal("refused stop wrote", state)
	}
	for _, reason := range append([]string{"response-policy-bogus"}, store.ReviewResponsePolicyReasons...) {
		tx, err := h.f.Admin.Pool.Begin()
		if err != nil {
			t.Fatal(err)
		}
		_, err = tx.Exec(`UPDATE review_runs SET state='failed',reason=$2 WHERE id=$1`, h.run.ID, reason)
		_ = tx.Rollback()
		if (err == nil) != (reason != "response-policy-bogus") {
			t.Fatal("reason check", reason, err)
		}
	}
	if !strings.Contains(strings.Join(store.ReviewStoppedReasons, ","), "response-policy-tool-arguments") {
		t.Fatal("stop feedback does not cover response-policy stops")
	}
}
