package modelbroker

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelmailbox"
)

type fixturePublicationDiagnostic string

func (e fixturePublicationDiagnostic) Error() string            { return "sensitive arbitrary exception" }
func (e fixturePublicationDiagnostic) PublicationStage() string { return string(e) }

type fixtureExitedWorker struct{ code int32 }

func (e fixtureExitedWorker) Error() string                 { return "sensitive arbitrary exception" }
func (e fixtureExitedWorker) PublicationStage() string      { return "before-observation" }
func (e fixtureExitedWorker) WorkerExitCode() (int32, bool) { return e.code, true }

func TestBrokerEmitsOnlyAllowlistedPublicationStage(t *testing.T) {
	for _, tc := range []struct {
		stage, want string
		err         error
	}{
		{"helper-transport", "publication-helper-transport", nil},
		{"before-observation", "publication-before-observation", nil},
		{"before-observation-unavailable", "publication-before-observation-unavailable", nil},
		{"helper-exit-124", "publication-helper-exit-124", nil},
		{"helper-exit-0", "publication-unknown", nil},
		{"helper-exit-256", "publication-unknown", nil},
		{"sensitive arbitrary exception", "publication-unknown", nil},
		{"", "publication-worker-exit-124", fixtureExitedWorker{124}},
	} {
		t.Run(tc.want, func(t *testing.T) {
			failure := tc.err
			if failure == nil {
				failure = fixturePublicationDiagnostic(tc.stage)
			}
			d, a, profile, request := brokerFixture(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(completionBody)
			}, publisherFunc(func(context.Context, modelmailbox.Envelope) error { return failure }))
			result, err := d.Deliver(context.Background(), a.ID, profile, request)
			if err == nil || result.FailureStage != tc.want || result.HandoffConfirmed {
				t.Fatal("unsafe diagnostic or handoff")
			}
			_, state, handed, _ := ledgerState(t, d.DB, a)
			if state != "ambiguous" || handed {
				t.Fatal("diagnostic changed terminal outcome")
			}
		})
	}
	if SafeFailureStage("sensitive arbitrary exception") != "unknown" {
		t.Fatal("diagnostic escaped allowlist")
	}
}

func TestPublicationWorkerExitStageIsBounded(t *testing.T) {
	for _, good := range []string{"publication-worker-exit-0", "publication-worker-exit-124", "publication-worker-exit-255"} {
		if SafeFailureStage(good) != good {
			t.Fatal(good)
		}
	}
	for _, bad := range []string{"publication-worker-exit-256", "publication-worker-exit-01", "publication-worker-exit--1", "publication-worker-exit-"} {
		if SafeFailureStage(bad) != "unknown" {
			t.Fatal(bad)
		}
	}
}

func TestPublicationHelperExitStageIsBounded(t *testing.T) {
	for _, good := range []string{"publication-helper-exit-1", "publication-helper-exit-3", "publication-helper-exit-124", "publication-helper-exit-255"} {
		if SafeFailureStage(good) != good {
			t.Fatal(good)
		}
	}
	for _, bad := range []string{"publication-helper-exit-0", "publication-helper-exit-256", "publication-helper-exit-03", "publication-helper-exit-"} {
		if SafeFailureStage(bad) != "unknown" {
			t.Fatal(bad)
		}
	}
}

// One publication gets PublicationBound, never beyond the mailbox window, so
// the transport can repeat a transiently failed pod observation (#1016).
func TestPublicationGetsItsBoundWithinTheMailboxWindow(t *testing.T) {
	var deadline time.Time
	var bounded bool
	d, a, profile, request := brokerFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(completionBody)
	}, publisherFunc(func(ctx context.Context, _ modelmailbox.Envelope) error {
		deadline, bounded = ctx.Deadline()
		return fixturePublicationDiagnostic("before-observation-unavailable")
	}))
	started := time.Now()
	result, err := d.Deliver(context.Background(), a.ID, profile, request)
	if err == nil || result.FailureStage != "publication-before-observation-unavailable" || result.HandoffConfirmed {
		t.Fatal("publication stop changed", result, err)
	}
	if !bounded || deadline.After(time.Now().Add(PublicationBound)) || deadline.Before(started.Add(PublicationBound-time.Second)) || deadline.After(time.UnixMilli(request.ExpiresAt)) {
		t.Fatal("publication bound", deadline.Sub(started))
	}
}

// Only a provider or deadline failure, where no response exists, may be
// followed by ending the worker and exporting its workspace (#1054); every
// publication step, where a response may have reached the worker, and every
// authorization, reservation or storage stop may not.
func TestModelFailureStageNamesOnlyCallsWithoutAResponse(t *testing.T) {
	for _, stage := range []string{"provider", "provider-request-too-large", "provider-rate-limited", "answer-truncated", "gateway", "deadline"} {
		if !ModelFailureStage(stage) || SafeFailureStage(stage) != stage {
			t.Fatal("salvageable stage", stage)
		}
	}
	for _, stage := range []string{"", "unknown", "configuration", "provider-time", "reservation", "claim", "authorization-dispatch", "authorization-dispatch-authority",
		"completion-commit", "response-envelope", "authorization-publication", "publication", "publication-expired", "publication-after-observation",
		"publication-worker-exit-124", "acknowledgement", "reservation-budget-exhausted", "request-too-large"} {
		if ModelFailureStage(stage) {
			t.Fatal("stage salvaged", stage)
		}
	}
}
