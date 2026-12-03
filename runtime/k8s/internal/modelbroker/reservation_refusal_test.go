package modelbroker

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelmailbox"
)

// A request that can never fit is a deterministic stop named by its reason,
// never ErrUncertain, and spends nothing; the ledger's own refusal of a call
// that does not fit the remaining budget is named the same way.
func TestBrokerNamesDeterministicReservationRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, stage, outcome string
		want                 error
	}{
		{"oversized", "request-too-large", "", ErrRejected},
		// The fixture allocation admits 10000 input bytes.
		{"over-budget", "reservation-budget-exhausted", "budget-exhausted", ErrNotClaimed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls, published atomic.Int32
			d, a, profile, request := brokerFixture(t, func(http.ResponseWriter, *http.Request) { calls.Add(1) }, publisherFunc(func(context.Context, modelmailbox.Envelope) error { published.Add(1); return nil }))
			pad := modelmailbox.MaxRequestBytes + 1
			if tc.name == "over-budget" {
				pad = 20000
			}
			request.Payload = bytes.Replace(request.Payload, []byte(`"content":"fixture"`), []byte(`"content":"`+string(bytes.Repeat([]byte("x"), pad))+`"`), 1)
			request.RequestSHA256 = modelmailbox.Digest(request.Payload)
			for attempt := 0; attempt < 2; attempt++ {
				result, err := d.Deliver(context.Background(), a.ID, profile, request)
				if !errors.Is(err, tc.want) || errors.Is(err, ErrUncertain) || result.FailureStage != tc.stage || result.Outcome != tc.outcome || result.DispatchAttempted {
					t.Fatalf("attempt %d: %+v %v", attempt, result, err)
				}
				if SafeFailureStage(result.FailureStage) != result.FailureStage {
					t.Fatal("stage escaped the allowlist", result.FailureStage)
				}
			}
			var count int
			if err := d.DB.Pool.QueryRow(`SELECT reserved_calls FROM model_budgets WHERE work_item_uuid=$1`, a.WorkItem).Scan(&count); err != nil || count != 0 || calls.Load() != 0 || published.Load() != 0 {
				t.Fatal("refused request spent budget or reached the provider")
			}
		})
	}
}

func TestReservationRefusalStagesAreBounded(t *testing.T) {
	for _, good := range []string{"request-too-large", "reservation", "reservation-request-too-large", "reservation-model-policy", "reservation-budget-exhausted", "reservation-inactive", "reservation-response-handoff-pending", "reservation-sequence-mismatch"} {
		if SafeFailureStage(good) != good {
			t.Fatal(good)
		}
	}
	for _, bad := range []string{"reservation-", "reservation-reserved", "reservation-existing", "reservation-invalid or conflicting model policy", "reservation-model-policy-x", "claim-budget-exhausted"} {
		if SafeFailureStage(bad) != "unknown" {
			t.Fatal(bad)
		}
	}
}
