package execution

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelbroker"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelmailbox"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// Issue #1650: a review call that fails at the model provider stops the
// review with the model call stop it followed (migration 0093), never the
// bare 'uncertain' the console read as an uncertain verdict and the funnel
// as a rejection: the gateway's named rate limit stops it as
// model-provider-rate-limited, any other provider failure as model-provider.
// Nothing is handed to the worker, and the failure stage is unchanged.
func TestReviewProviderFailureStopsWithTheModelStop(t *testing.T) {
	for name, c := range map[string]struct {
		header string
		stage  string
		reason string
	}{
		"rate-limited": {modelbroker.RateLimitedFailure, "provider-rate-limited", "model-provider-rate-limited"},
		"provider":     {"", "provider", "model-provider"},
	} {
		t.Run(name, func(t *testing.T) {
			profile := []byte(`{"version":"ai-sdlc.reviewer-profile/v1","model":"review-model","maxSteps":2,"maxSeconds":90,"maxTokens":2048,"aDevSHA256":"` + strings.Repeat("a", 64) + `"}`)
			f, db, run := reviewJournalFixture(t, authority.Digest(profile))
			claim := claimReview(t, db, run)
			pod := startReviewFixture(t, db, claim)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if c.header != "" {
					w.Header().Set(modelbroker.ModelFailureHeader, c.header)
				}
				w.WriteHeader(http.StatusBadGateway)
			}))
			defer server.Close()
			provider, e := modelbroker.NewProvider(modelbroker.ProviderConfig{Endpoint: server.URL + "/v1/chat/completions", BearerToken: strings.Repeat("x", 48), AllowLoopbackHTTP: true})
			if e != nil {
				t.Fatal(e)
			}
			handed := 0
			d := modelbroker.ReviewDispatcher{DB: db, Provider: provider, ConfigurationDigest: run.ConfigurationDigest,
				Authority: reviewAuthorityFunc(func(context.Context, store.ReviewRun, store.ReviewClaim) (time.Time, error) { return claim.Until, nil }),
				Mailbox:   reviewPublisherFunc(func(context.Context, modelmailbox.Envelope) error { handed++; return nil }),
			}
			raw := []byte(`{"model":"review-model","max_tokens":2048,"tools":[{"type":"function","function":{"name":"read_file","parameters":{"type":"object"}}}],"tool_choice":"auto","messages":[{"role":"system","content":"Review"},{"role":"user","content":"Inspect source"}]}`)
			request := modelmailbox.Envelope{Version: modelmailbox.Version, Kind: "request", Attempt: fmt.Sprintf("%s-1", run.WorkItem), PodUID: pod, Sequence: 1,
				RequestSHA256: modelmailbox.Digest(raw), ExpiresAt: time.Now().Add(time.Minute).UnixMilli(), Payload: raw}
			result, err := d.DeliverReview(context.Background(), claim, profile, request)
			if err == nil || result.FailureStage != c.stage || !result.DispatchAttempted || result.HandoffConfirmed || handed != 0 {
				t.Fatal("provider failure", result, err, handed)
			}
			var state, reason string
			if f.Admin.Pool.QueryRow(`SELECT state,reason FROM review_runs WHERE id=$1`, run.ID).Scan(&state, &reason) != nil || state != "failed" || reason != c.reason {
				t.Fatal("stop", state, reason)
			}
			if store.ReviewModelStop(reason) != strings.TrimPrefix(c.reason, "model-") {
				t.Fatal("model stop", reason)
			}
		})
	}
}
