package execution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelbroker"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelmailbox"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/reviewresult"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

type reviewAuthorityFunc func(context.Context, store.ReviewRun, store.ReviewClaim) (time.Time, error)

func (f reviewAuthorityFunc) AuthorizeReview(ctx context.Context, r store.ReviewRun, c store.ReviewClaim) (time.Time, error) {
	return f(ctx, r, c)
}

type reviewPublisherFunc func(context.Context, modelmailbox.Envelope) error

func (f reviewPublisherFunc) Publish(ctx context.Context, e modelmailbox.Envelope) error {
	return f(ctx, e)
}
func TestReviewDispatcherRealJournal(t *testing.T) {
	for _, scenario := range []string{"approve", "mutation", "implicit", "revoked-before", "revoked-after", "lost-provider", "lost-publish", "mutated-publish", "lost-reservation", "lost-completion", "lost-ack", "expired-completion", "expired-ack", "revoked-during-authority"} {
		t.Run(scenario, func(t *testing.T) {
			profile := []byte(`{"version":"ai-sdlc.reviewer-profile/v1","model":"review-model","maxSteps":4,"maxSeconds":90,"maxTokens":2048,"aDevSHA256":"` + strings.Repeat("a", 64) + `"}`)
			f, db, run := reviewJournalFixture(t, authority.Digest(profile))
			c := claimReview(t, db, run)
			pod := startReviewFixture(t, db, c)
			var calls, publications, authorizations atomic.Int32
			var revoked atomic.Bool
			if scenario == "revoked-before" {
				revoked.Store(true)
			}
			final := "Inspected source.\nVERDICT: approve"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// Drain the bounded request before responding; this exercises real HTTP
				// without inducing a server-side unread-body connection reset.
				raw, e := io.ReadAll(io.LimitReader(r.Body, 131073))
				if e != nil || len(raw) > 131072 {
					w.WriteHeader(400)
					return
				}
				n := calls.Add(1)
				if scenario == "lost-provider" {
					w.WriteHeader(503)
					return
				}
				if scenario == "revoked-after" {
					revoked.Store(true)
				}
				message := map[string]any{"role": "assistant", "content": final}
				finish := "stop"
				if n == 1 {
					name, args := "read_file", `{"path":"src/a.js"}`
					if scenario == "mutation" {
						name, args = "run_shell", `{"command":"true"}`
					}
					message["content"] = nil
					message["tool_calls"] = []any{map[string]any{"id": "call-1", "type": "function", "function": map[string]string{"name": name, "arguments": args}}}
					finish = "tool_calls"
				}
				if n == 2 && scenario == "implicit" {
					message["content"] = "Looks good"
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"model": "review-model", "choices": []any{map[string]any{"index": 0, "finish_reason": finish, "message": message}}})
			}))
			defer server.Close()
			provider, e := modelbroker.NewProvider(modelbroker.ProviderConfig{Endpoint: server.URL + "/v1/chat/completions", BearerToken: strings.Repeat("x", 48), AllowLoopbackHTTP: true})
			if e != nil {
				t.Fatal(e)
			}
			d := modelbroker.ReviewDispatcher{DB: db, Provider: provider, ConfigurationDigest: run.ConfigurationDigest,
				Authority: reviewAuthorityFunc(func(context.Context, store.ReviewRun, store.ReviewClaim) (time.Time, error) {
					if revoked.Load() {
						return time.Time{}, errors.New("revoked")
					}
					n := authorizations.Add(1)
					if scenario == "revoked-during-authority" && n == 2 {
						if _, e := f.Admin.Pool.Exec(`REVOKE UPDATE ON review_runs FROM aisdlc_verifier`); e != nil {
							return time.Time{}, e
						}
						if db.StopReview(context.Background(), c, "uncertain") == nil {
							t.Error("expected durable stop fault")
						}
						if _, e := f.Admin.Pool.Exec(`GRANT UPDATE ON review_runs TO aisdlc_verifier`); e != nil {
							return time.Time{}, e
						}
						return c.Until, nil
					}
					if (scenario == "expired-completion" && n == 3) || (scenario == "expired-ack" && n == 5) {
						lock, e := f.Admin.Pool.Begin()
						if e != nil {
							return time.Time{}, e
						}
						if _, e = lock.Exec(`SELECT 1 FROM review_model_calls WHERE run_id=$1 FOR UPDATE`, c.ID); e != nil {
							_ = lock.Rollback()
							return time.Time{}, e
						}
						go func() { time.Sleep(400 * time.Millisecond); _ = lock.Rollback() }()
						return time.Now().Add(100 * time.Millisecond), nil
					}
					return c.Until, nil
				}),
				Mailbox: reviewPublisherFunc(func(_ context.Context, envelope modelmailbox.Envelope) error {
					publications.Add(1)
					if scenario == "lost-publish" {
						return errors.New("lost reply")
					}
					if scenario == "mutated-publish" {
						envelope.Payload[0] = 'x'
					}
					return nil
				}),
			}
			var dropped <-chan struct{}
			// Each authority check commits its claim observation transaction. Fault the
			// real reservation/completion/ACK COMMIT, not a fake DB method.
			switch scenario {
			case "lost-reservation":
				d.DB, dropped = executionCommitFault(t, 3, "verifier")
			case "lost-completion":
				d.DB, dropped = executionCommitFault(t, 8, "verifier")
			case "lost-ack":
				d.DB, dropped = executionCommitFault(t, 13, "verifier")
			}
			request := func(sequence uint64) modelmailbox.Envelope {
				raw := []byte(`{"model":"review-model","max_tokens":2048,"messages":[{"role":"user","content":"Inspect source"}]}`)
				return modelmailbox.Envelope{Version: modelmailbox.Version, Kind: "request", Attempt: fmt.Sprintf("%s-1", run.WorkItem), PodUID: pod, Sequence: sequence, RequestSHA256: modelmailbox.Digest(raw), ExpiresAt: time.Now().Add(time.Minute).UnixMilli(), Payload: raw}
			}
			result, err := d.DeliverReview(context.Background(), c, profile, request(1))
			if scenario == "approve" || scenario == "implicit" {
				if err != nil || !result.HandoffConfirmed {
					t.Fatal("read handoff", result, err)
				}
				result, err = d.DeliverReview(context.Background(), c, profile, request(2))
			}
			if scenario == "approve" {
				evidence, e := db.ReadReviewModelEvidence(context.Background(), c)
				if err != nil || !result.HandoffConfirmed || e != nil || len(evidence) != 2 || calls.Load() != 2 || publications.Load() != 2 {
					t.Fatal("review delivery", result, err, e)
				}
				if modelbroker.MatchReviewSummary(reviewresult.Result{Verdict: "approve", FinalMessage: final, Iterations: 2, ReadCalls: 1}, evidence) != nil {
					t.Fatal("independent evidence mismatch")
				}
				if _, e = d.DeliverReview(context.Background(), c, profile, request(3)); e == nil || calls.Load() != 2 {
					t.Fatal("conversation continued after final verdict")
				}
			} else {
				if err == nil || result.HandoffConfirmed {
					t.Fatal("unsafe delivery accepted", result)
				}
				var state string
				if f.Admin.Pool.QueryRow(`SELECT state FROM review_runs WHERE id=$1`, run.ID).Scan(&state) != nil || state != "failed" {
					t.Fatal("unsafe parent not stopped", state)
				}
				if scenario == "expired-ack" && result.FailureStage != "acknowledgement" {
					t.Fatal("ACK did not honor final deadline", result)
				}
				if scenario == "expired-completion" && result.FailureStage != "completion-commit" {
					t.Fatal("completion did not honor final deadline", result)
				}
				before := calls.Load()
				d.DB = db
				if _, e = d.DeliverReview(context.Background(), c, profile, request(1)); e == nil || calls.Load() != before {
					t.Fatal("uncertain attempt replayed")
				}
				if _, e = db.ReadReviewModelEvidence(context.Background(), c); e == nil {
					t.Fatal("unsafe attempt became evidence")
				}
				if (scenario == "mutation" || scenario == "revoked-after" || scenario == "lost-completion") && publications.Load() != 0 {
					t.Fatal("unsafe provider response reached worker")
				}
				if (scenario == "revoked-before" || scenario == "lost-reservation" || scenario == "revoked-during-authority") && calls.Load() != 0 {
					t.Fatal("unclaimed provider call")
				}
			}
			if dropped != nil {
				select {
				case <-dropped:
				case <-time.After(time.Second):
					t.Fatal("COMMIT reply not dropped")
				}
			}
		})
	}
}

// A provider HTTP 413 is the gateway saying the request does not fit the
// upstream's limit (#1015): the review dispatcher names that stop
// "provider-request-too-large" (the same mapping the generator path applies),
// returns uncertain, and stops its own run — never published, never replayed.
func TestReviewProviderTooLargeStopsRunUncertain(t *testing.T) {
	profile := []byte(`{"version":"ai-sdlc.reviewer-profile/v1","model":"review-model","maxSteps":4,"maxSeconds":90,"maxTokens":2048,"aDevSHA256":"` + strings.Repeat("a", 64) + `"}`)
	f, db, run := reviewJournalFixture(t, authority.Digest(profile))
	c := claimReview(t, db, run)
	pod := startReviewFixture(t, db, c)
	var calls, publications atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, 131073))
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(413)
		w.Write([]byte(`{"error":{"message":"upstream request too large"}}`))
	}))
	defer server.Close()
	provider, e := modelbroker.NewProvider(modelbroker.ProviderConfig{Endpoint: server.URL + "/v1/chat/completions", BearerToken: strings.Repeat("x", 48), AllowLoopbackHTTP: true})
	if e != nil {
		t.Fatal(e)
	}
	d := modelbroker.ReviewDispatcher{DB: db, Provider: provider, ConfigurationDigest: run.ConfigurationDigest,
		Authority: reviewAuthorityFunc(func(_ context.Context, _ store.ReviewRun, claim store.ReviewClaim) (time.Time, error) {
			return claim.Until, nil
		}),
		Mailbox: reviewPublisherFunc(func(context.Context, modelmailbox.Envelope) error {
			publications.Add(1)
			return nil
		}),
	}
	raw := []byte(`{"model":"review-model","max_tokens":2048,"messages":[{"role":"user","content":"Inspect source"}]}`)
	request := modelmailbox.Envelope{Version: modelmailbox.Version, Kind: "request", Attempt: fmt.Sprintf("%s-1", run.WorkItem), PodUID: pod, Sequence: 1, RequestSHA256: modelmailbox.Digest(raw), ExpiresAt: time.Now().Add(time.Minute).UnixMilli(), Payload: raw}
	result, err := d.DeliverReview(context.Background(), c, profile, request)
	if err == nil || result.HandoffConfirmed || !result.DispatchAttempted || result.FailureStage != "provider-request-too-large" {
		t.Fatal("413 not named provider-request-too-large", result, err)
	}
	if calls.Load() != 1 || publications.Load() != 0 {
		t.Fatal("provider retries or a publication escaped", calls.Load(), publications.Load())
	}
	var state string
	if f.Admin.Pool.QueryRow(`SELECT state FROM review_runs WHERE id=$1`, run.ID).Scan(&state) != nil || state != "failed" {
		t.Fatal("uncertain parent not stopped", state)
	}
	// A retry cannot spend a second call or reach the mailbox.
	request.Sequence = 2
	result, err = d.DeliverReview(context.Background(), c, profile, request)
	if err == nil || result.DispatchAttempted || calls.Load() != 1 || publications.Load() != 0 {
		t.Fatal("413 retry escaped stop", result, err)
	}
}

// One review publication gets PublicationBound, never beyond the mailbox
// window, so the transport can repeat a transiently failed pod observation
// (#1016, #1020).
func TestReviewPublicationGetsItsBoundWithinTheMailboxWindow(t *testing.T) {
	profile := []byte(`{"version":"ai-sdlc.reviewer-profile/v1","model":"review-model","maxSteps":4,"maxSeconds":90,"maxTokens":2048,"aDevSHA256":"` + strings.Repeat("a", 64) + `"}`)
	_, db, run := reviewJournalFixture(t, authority.Digest(profile))
	c := claimReview(t, db, run)
	pod := startReviewFixture(t, db, c)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, 131073))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"model": "review-model", "choices": []any{map[string]any{"index": 0, "finish_reason": "tool_calls", "message": map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{"id": "call-1", "type": "function", "function": map[string]string{"name": "read_file", "arguments": `{"path":"src/a.js"}`}}}}}}})
	}))
	defer server.Close()
	provider, e := modelbroker.NewProvider(modelbroker.ProviderConfig{Endpoint: server.URL + "/v1/chat/completions", BearerToken: strings.Repeat("x", 48), AllowLoopbackHTTP: true})
	if e != nil {
		t.Fatal(e)
	}
	var deadline time.Time
	var bounded bool
	d := modelbroker.ReviewDispatcher{DB: db, Provider: provider, ConfigurationDigest: run.ConfigurationDigest,
		Authority: reviewAuthorityFunc(func(_ context.Context, _ store.ReviewRun, claim store.ReviewClaim) (time.Time, error) {
			return claim.Until, nil
		}),
		Mailbox: reviewPublisherFunc(func(ctx context.Context, _ modelmailbox.Envelope) error {
			deadline, bounded = ctx.Deadline()
			return errors.New("publication unavailable")
		}),
	}
	raw := []byte(`{"model":"review-model","max_tokens":2048,"messages":[{"role":"user","content":"Inspect source"}]}`)
	request := modelmailbox.Envelope{Version: modelmailbox.Version, Kind: "request", Attempt: fmt.Sprintf("%s-1", run.WorkItem), PodUID: pod, Sequence: 1, RequestSHA256: modelmailbox.Digest(raw), ExpiresAt: time.Now().Add(time.Minute).UnixMilli(), Payload: raw}
	started := time.Now()
	result, err := d.DeliverReview(context.Background(), c, profile, request)
	if err == nil || result.FailureStage != "publication" || result.HandoffConfirmed {
		t.Fatal("publication stop changed", result, err)
	}
	if !bounded || deadline.After(time.Now().Add(modelbroker.PublicationBound)) || deadline.Before(started.Add(modelbroker.PublicationBound-time.Second)) || deadline.After(time.UnixMilli(request.ExpiresAt)) {
		t.Fatal("publication bound", deadline.Sub(started))
	}
}

// A publication that used up the shared deadline still leaves the
// acknowledgement its own reserve: the ack runs on a context of its own,
// bounded by live authority, so a confirmed publication is acknowledged and
// journaled as handed off instead of stopping uncertain (#1020).
func TestReviewAcknowledgementSurvivesAnExhaustedPublicationDeadline(t *testing.T) {
	profile := []byte(`{"version":"ai-sdlc.reviewer-profile/v1","model":"review-model","maxSteps":4,"maxSeconds":90,"maxTokens":2048,"aDevSHA256":"` + strings.Repeat("a", 64) + `"}`)
	f, db, run := reviewJournalFixture(t, authority.Digest(profile))
	c := claimReview(t, db, run)
	pod := startReviewFixture(t, db, c)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, 131073))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"model": "review-model", "choices": []any{map[string]any{"index": 0, "finish_reason": "tool_calls", "message": map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{"id": "call-1", "type": "function", "function": map[string]string{"name": "read_file", "arguments": `{"path":"src/a.js"}`}}}}}}})
	}))
	defer server.Close()
	provider, e := modelbroker.NewProvider(modelbroker.ProviderConfig{Endpoint: server.URL + "/v1/chat/completions", BearerToken: strings.Repeat("x", 48), AllowLoopbackHTTP: true})
	if e != nil {
		t.Fatal(e)
	}
	ctx, exhaust := context.WithCancel(context.Background())
	defer exhaust()
	d := modelbroker.ReviewDispatcher{DB: db, Provider: provider, ConfigurationDigest: run.ConfigurationDigest,
		Authority: reviewAuthorityFunc(func(_ context.Context, _ store.ReviewRun, claim store.ReviewClaim) (time.Time, error) {
			return claim.Until, nil
		}),
		// The publication succeeds, but the shared deadline it ran under is
		// gone by the time it returns.
		Mailbox: reviewPublisherFunc(func(context.Context, modelmailbox.Envelope) error {
			exhaust()
			return nil
		}),
	}
	raw := []byte(`{"model":"review-model","max_tokens":2048,"messages":[{"role":"user","content":"Inspect source"}]}`)
	request := modelmailbox.Envelope{Version: modelmailbox.Version, Kind: "request", Attempt: fmt.Sprintf("%s-1", run.WorkItem), PodUID: pod, Sequence: 1, RequestSHA256: modelmailbox.Digest(raw), ExpiresAt: time.Now().Add(time.Minute).UnixMilli(), Payload: raw}
	result, err := d.DeliverReview(ctx, c, profile, request)
	if err != nil || !result.HandoffConfirmed {
		t.Fatal("confirmed publication not acknowledged", result, err)
	}
	var state string
	if e := f.Admin.Pool.QueryRow(`SELECT state FROM review_model_calls WHERE run_id=$1 AND sequence=1`, c.ID).Scan(&state); e != nil || state != "handed-off" {
		t.Fatal("acknowledgement not journaled", state, e)
	}
}
