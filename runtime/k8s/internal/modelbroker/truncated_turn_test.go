package modelbroker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelmailbox"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// The gateway names an answer the upstream cut at its token limit (issue
// #1846) with ModelFailureHeader AnswerTruncatedFailure on a 502: only that
// exact single value on a 502 is ErrAnswerTruncated, still an ErrProvider
// for callers that do not name it (the review dispatch). Another status,
// value or a repeated header is a generic provider failure, and a success
// carrying it is a success.
func TestProviderNamesOnlyTheGatewaysTruncatedAnswer(t *testing.T) {
	cases := []struct {
		status    int
		headers   []string
		truncated bool
	}{
		{502, []string{AnswerTruncatedFailure}, true},
		{502, nil, false},
		{400, []string{AnswerTruncatedFailure}, false},
		{500, []string{AnswerTruncatedFailure}, false},
		{503, []string{AnswerTruncatedFailure}, false},
		{502, []string{AnswerTruncatedFailure, AnswerTruncatedFailure}, false},
		{502, []string{"Answer-Truncated"}, false},
		{502, []string{"answer-truncated-x"}, false},
		{502, []string{RateLimitedFailure}, false},
	}
	for _, c := range cases {
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			_, _ = io.Copy(io.Discard, r.Body)
			for _, value := range c.headers {
				w.Header().Add(ModelFailureHeader, value)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(c.status)
			_, _ = io.WriteString(w, `{"error":{"message":"completion backend unavailable"}}`)
		}))
		provider := gatewayProvider(t, server.URL)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_, err := provider.invoke(ctx, []byte(`{}`), 1024)
		cancel()
		server.Close()
		if !errors.Is(err, ErrProvider) || errors.Is(err, ErrAnswerTruncated) != c.truncated || calls.Load() != 1 {
			t.Fatalf("status %d headers %q: %v (calls %d)", c.status, c.headers, err, calls.Load())
		}
		if c.truncated && (errors.Is(err, ErrUpstreamRateLimited) || errors.Is(err, ErrGatewayRefused)) {
			t.Fatalf("truncation read as another failure: %v", err)
		}
		if stage := generatorCallStage(err); (stage == "answer-truncated") != c.truncated {
			t.Fatalf("status %d headers %q: stage %s", c.status, c.headers, stage)
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set(ModelFailureHeader, AnswerTruncatedFailure)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(completionBody)
	}))
	defer server.Close()
	raw, err := gatewayProvider(t, server.URL).invoke(context.Background(), []byte(`{}`), 1024)
	if err != nil || !bytes.Equal(raw, completionBody) {
		t.Fatal("a success carrying the header", err)
	}
	// The review dispatch does not name it: its stop stays model-provider.
	if providerStop(ErrAnswerTruncated) != "provider" {
		t.Fatal("review stop changed")
	}
}

// The truncated turn is fixed, valid response bytes: an empty assistant
// message whose finish_reason names the cut, with no content and no tool
// call, admitted by the mailbox's response envelope and well under any
// response limit.
func TestTruncatedTurnIsAFixedContentFreeCompletion(t *testing.T) {
	turn := modelmailbox.TruncatedTurn()
	if modelmailbox.Digest(turn) != modelmailbox.TruncatedTurnDigest || len(turn) > 256 {
		t.Fatal("truncated turn digest or size")
	}
	turn[0] = '!'
	if modelmailbox.Digest(modelmailbox.TruncatedTurn()) != modelmailbox.TruncatedTurnDigest {
		t.Fatal("a caller changed the shared truncated turn")
	}
	if !bytes.Contains(modelmailbox.TruncatedTurn(), []byte(`"message":{"role":"assistant","content":""},"finish_reason":"length"`)) ||
		bytes.Contains(modelmailbox.TruncatedTurn(), []byte("tool_calls")) {
		t.Fatal("truncated turn shape")
	}
}

// truncationFixture is brokerFixture whose provider answers each call by
// the next of answers ("truncated": the gateway's named truncation, "ok": a
// completion) and whose publisher records each envelope.
type truncationFixture struct {
	dispatcher Dispatcher
	allocation store.ModelAllocation
	profile    []byte
	request    modelmailbox.Envelope
	calls      atomic.Int32
	mu         sync.Mutex
	published  []modelmailbox.Envelope
}

func newTruncationFixture(t *testing.T, answers ...string) *truncationFixture {
	t.Helper()
	f := &truncationFixture{}
	f.dispatcher, f.allocation, f.profile, f.request = brokerFixture(t, func(w http.ResponseWriter, r *http.Request) {
		n := int(f.calls.Add(1))
		w.Header().Set("Content-Type", "application/json")
		if n > len(answers) || answers[n-1] != "ok" {
			w.Header().Set(ModelFailureHeader, AnswerTruncatedFailure)
			w.WriteHeader(502)
			_, _ = w.Write([]byte(`{"error":{"message":"completion backend unavailable"}}`))
			return
		}
		_, _ = w.Write(completionBody)
	}, publisherFunc(func(ctx context.Context, e modelmailbox.Envelope) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.published = append(f.published, e)
		return nil
	}))
	return f
}

// deliver delivers request sequence n (each with its own bytes).
func (f *truncationFixture) deliver(t *testing.T, d Dispatcher, n int) (Result, error) {
	t.Helper()
	body := []byte(fmt.Sprintf(`{"model":"fixture-model","messages":[{"role":"user","content":"fixture %d"}],"stream":false,"max_tokens":64}`, n))
	request := f.request
	request.Sequence, request.Payload, request.RequestSHA256 = uint64(n), body, modelmailbox.Digest(body)
	return d.Deliver(context.Background(), f.allocation.ID, f.profile, request)
}

type ledgerCall struct {
	state, digest string
	status        int
	handed        bool
}

func ledgerCalls(t *testing.T, db *store.DB, a store.ModelAllocation) (string, []ledgerCall) {
	t.Helper()
	var parent string
	if err := db.Pool.QueryRow(`SELECT b.state FROM model_allocations a JOIN model_budgets b ON b.work_item_uuid=a.work_item_uuid WHERE a.id=$1`, a.ID).Scan(&parent); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Pool.Query(`SELECT sequence,state,COALESCE(response_sha256,''),COALESCE(response_status,0),response_handed_off_at IS NOT NULL FROM model_calls WHERE allocation_id=$1 ORDER BY sequence`, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var calls []ledgerCall
	for rows.Next() {
		var sequence int
		var c ledgerCall
		if err = rows.Scan(&sequence, &c.state, &c.digest, &c.status, &c.handed); err != nil {
			t.Fatal(err)
		}
		if sequence != len(calls)+1 {
			t.Fatalf("ledger sequences not consecutive: %d after %d", sequence, len(calls))
		}
		calls = append(calls, c)
	}
	return parent, calls
}

// Issue #1846, truncate once and recover: a cut answer is completed with the
// fixed truncated turn and handed to the engine through the ordinary
// commit, publication and acknowledgement; nothing is re-sent, and the next
// request is the next sequence, answered as usual. A second cut answer is
// recovered the same way, while the allocation has handed fewer than
// MaxTruncatedTurns; the next one stops the generation as answer-truncated,
// a salvageable model failure: the call is abandoned and final, nothing is
// published for it, and the allocation admits no further request.
func TestBrokerRecoversATruncatedAnswerWithinItsBudget(t *testing.T) {
	f := newTruncationFixture(t, "truncated", "ok", "truncated", "truncated")
	for n, want := range []struct {
		truncated bool
		payload   []byte
	}{{true, modelmailbox.TruncatedTurn()}, {false, completionBody}, {true, modelmailbox.TruncatedTurn()}} {
		result, err := f.deliver(t, f.dispatcher, n+1)
		if err != nil || !result.HandoffConfirmed || result.Outcome != "handed-off" || result.TruncatedTurn != want.truncated || result.FailureStage != "" {
			t.Fatalf("sequence %d: %+v %v", n+1, result, err)
		}
		f.mu.Lock()
		last := f.published[len(f.published)-1]
		f.mu.Unlock()
		if len(f.published) != n+1 || last.Sequence != uint64(n+1) || last.Status != 200 || !bytes.Equal(last.Payload, want.payload) {
			t.Fatalf("sequence %d published %d: %+v", n+1, len(f.published), last)
		}
	}
	result, err := f.deliver(t, f.dispatcher, 4)
	if !errors.Is(err, ErrUncertain) || !result.DispatchAttempted || result.HandoffConfirmed || result.TruncatedTurn ||
		result.FailureStage != "answer-truncated" || !ModelFailureStage(result.FailureStage) || SafeFailureStage(result.FailureStage) != "answer-truncated" {
		t.Fatalf("budget spent: %+v %v", result, err)
	}
	if f.calls.Load() != 4 || len(f.published) != 3 {
		t.Fatalf("provider calls %d, published %d", f.calls.Load(), len(f.published))
	}
	parent, calls := ledgerCalls(t, f.dispatcher.DB, f.allocation)
	if parent != "stopped" || len(calls) != 4 {
		t.Fatalf("ledger: %s %+v", parent, calls)
	}
	for i, c := range calls[:3] {
		truncated := i != 1
		if c.state != "completed" || !c.handed || c.status != 200 || (c.digest == modelmailbox.TruncatedTurnDigest) != truncated {
			t.Fatalf("call %d: %+v", i+1, c)
		}
	}
	if c := calls[3]; c.state != "ambiguous" || c.handed || c.digest != "" {
		t.Fatalf("stopped call: %+v", c)
	}
	if used, err := f.dispatcher.DB.CountModelResponses(context.Background(), f.allocation.ID, modelmailbox.TruncatedTurnDigest); err != nil || used != MaxTruncatedTurns {
		t.Fatal("truncated turns counted", used, err)
	}
	// The stopped call is final: neither its replay nor the next sequence
	// reaches the provider or the engine.
	for _, n := range []int{4, 5} {
		result, err = f.deliver(t, f.dispatcher, n)
		if err == nil || result.DispatchAttempted || result.HandoffConfirmed || f.calls.Load() != 4 || len(f.published) != 3 {
			t.Fatalf("after the stop, sequence %d: %+v %v", n, result, err)
		}
	}
}

// Issue #1846, repeated truncation: consecutive cut answers are recovered
// MaxTruncatedTurns times and the next stops as answer-truncated. The budget
// is the durable ledger's, not the dispatcher's memory: a new dispatcher (a
// restarted controller) for the same allocation still stops.
func TestBrokerRepeatedTruncationStopsNamedAcrossDispatchers(t *testing.T) {
	f := newTruncationFixture(t)
	for n := 1; n <= MaxTruncatedTurns; n++ {
		result, err := f.deliver(t, f.dispatcher, n)
		if err != nil || !result.HandoffConfirmed || !result.TruncatedTurn {
			t.Fatalf("turn %d: %+v %v", n, result, err)
		}
	}
	restarted := Dispatcher{DB: f.dispatcher.DB, Provider: f.dispatcher.Provider, Mailbox: f.dispatcher.Mailbox, Authority: f.dispatcher.Authority}
	result, err := f.deliver(t, restarted, MaxTruncatedTurns+1)
	if !errors.Is(err, ErrUncertain) || result.FailureStage != "answer-truncated" || result.HandoffConfirmed || result.TruncatedTurn {
		t.Fatalf("budget spent: %+v %v", result, err)
	}
	parent, calls := ledgerCalls(t, f.dispatcher.DB, f.allocation)
	if parent != "stopped" || len(calls) != MaxTruncatedTurns+1 || calls[MaxTruncatedTurns].state != "ambiguous" || int(f.calls.Load()) != MaxTruncatedTurns+1 || len(f.published) != MaxTruncatedTurns {
		t.Fatalf("ledger %s %+v calls %d published %d", parent, calls, f.calls.Load(), len(f.published))
	}
}

// A count the ledger cannot read is no truncated turn left: the generation
// stops as answer-truncated rather than hand an unbounded turn.
func TestTruncatedTurnBudgetFailsClosed(t *testing.T) {
	dsn := os.Getenv("AI_SDLC_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("real PostgreSQL fixture required")
	}
	db, err := store.Open(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	ref := store.ModelCallRef{AllocationID: store.NewID(), PodUID: store.NewID(), Sequence: 1, RequestSHA256: modelmailbox.Digest([]byte("x"))}
	if !(Dispatcher{DB: db}).truncatedTurnLeft(context.Background(), ref) {
		t.Fatal("an allocation without truncated turns has none left")
	}
	if (Dispatcher{DB: db}).truncatedTurnLeft(context.Background(), store.ModelCallRef{AllocationID: "not-a-uuid"}) {
		t.Fatal("an invalid allocation granted a truncated turn")
	}
	db.Close()
	if (Dispatcher{DB: db}).truncatedTurnLeft(context.Background(), ref) {
		t.Fatal("an unreadable count granted a truncated turn")
	}
}
