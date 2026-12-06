package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelmailbox"
)

// A request that can never be reserved is a typed, deterministic refusal
// with an enumerated reason, refused before any database access (the zero DB
// has no pool), never an error the broker must treat as uncertain.
func TestModelReservationRefusalsAreDeterministic(t *testing.T) {
	ctx := context.Background()
	valid := []byte(`{"model":"fixture-model","messages":[{"role":"user","content":"x"}],"max_tokens":64}`)
	oversized := append([]byte(`{"model":"fixture-model","messages":[{"role":"user","content":"`), bytes.Repeat([]byte("x"), modelmailbox.MaxRequestBytes)...)
	oversized = append(oversized, `"}]}`...)
	db := &DB{}
	for name, tc := range map[string]struct {
		payload  []byte
		window   time.Duration
		sequence int
		want     string
	}{
		"request-too-large": {oversized, time.Minute, 1, RefusalRequestTooLarge},
		"window":            {valid, 30 * time.Second, 1, RefusalModelPolicy},
		"shape":             {[]byte(`{"model":"fixture-model","messages":[]}`), time.Minute, 1, RefusalModelPolicy},
		"sequence":          {valid, time.Minute, modelmailbox.MaxRequests + 1, RefusalModelPolicy},
		"empty":             {nil, time.Minute, 1, RefusalModelPolicy},
	} {
		t.Run(name, func(t *testing.T) {
			for attempt := 0; attempt < 2; attempt++ {
				d, err := db.ReserveModelCallWithin(ctx, NewID(), NewID(), tc.sequence, tc.payload, tc.window)
				if ModelRefusalReason(err) != tc.want || d.Reason != "" || !errors.Is(err, errModelPolicy) {
					t.Fatalf("refusal %q, want %q (%+v)", ModelRefusalReason(err), tc.want, d)
				}
			}
		})
	}
	review := ReviewClaim{ID: NewID()}
	if _, err := db.BeginReviewModelCall(ctx, review, NewID(), 1, oversized); ModelRefusalReason(err) != RefusalRequestTooLarge {
		t.Fatalf("review refusal %v", err)
	}
	if _, err := db.BeginReviewModelCall(ctx, review, "not-a-pod", 1, valid); ModelRefusalReason(err) != RefusalModelPolicy {
		t.Fatalf("review refusal %v", err)
	}
}

// Storage failures and unknown reasons are never reported as refusals.
func TestModelRefusalReasonIsBounded(t *testing.T) {
	for _, err := range []error{nil, sql.ErrConnDone, fmt.Errorf("begin transaction: %w", context.DeadlineExceeded), errModelPolicy, ModelRefusal{"payload text"}, ErrExecution} {
		if reason := ModelRefusalReason(err); reason != "" {
			t.Fatalf("%v reported as refusal %q", err, reason)
		}
	}
	if ModelRefusalReason(fmt.Errorf("wrapped: %w", ModelRefusal{RefusalBudgetExhausted})) != RefusalBudgetExhausted {
		t.Fatal("wrapped refusal lost its reason")
	}
}
