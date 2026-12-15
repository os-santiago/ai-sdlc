package verificationflow

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repositorytests"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// Issue #898: the decide reason recorded with a stop is the refusal's own
// known reason, and only for a decision refusal.
func TestStopDecisionNamesOnlyAKnownRefusalReason(t *testing.T) {
	for name, c := range map[string]struct {
		reason  string
		refused DecisionError
		want    string
	}{
		"no test change":      {"comparison-failed", DecisionError{Reason: "no-test-change"}, "no-test-change"},
		"candidate failed":    {"comparison-failed", DecisionError{Reason: "candidate-failed"}, "candidate-failed"},
		"secret":              {"comparison-failed", DecisionError{Reason: SecretRefusal}, SecretRefusal},
		"already satisfied":   {"comparison-failed", DecisionError{Reason: "already-satisfied"}, "already-satisfied"},
		"unknown reason":      {"comparison-failed", DecisionError{Reason: "made-up"}, ""},
		"no refusal":          {"comparison-failed", DecisionError{}, ""},
		"uncertain stop":      {"uncertain", DecisionError{Reason: "regression"}, ""},
		"uncertain no reason": {"uncertain", DecisionError{}, ""},
		// Issue #1092 (schema 69): an infrastructure stop names its reason
		// on the uncertain stop, never on a refusal.
		"infrastructure":            {"uncertain", DecisionError{Reason: repositorytests.CandidateDependenciesUnavailable}, repositorytests.CandidateDependenciesUnavailable},
		"infrastructure as refusal": {"comparison-failed", DecisionError{Reason: repositorytests.CandidateDependenciesUnavailable}, ""},
	} {
		if got := stopDecision(c.reason, c.refused); got != c.want {
			t.Fatal(name, got)
		}
	}
}

// The store's closed decision set (and the CHECK of migrations 0050, 0058
// and 0067, tested in store) is exactly the set of reasons the verifier may name.
func TestStoreDecisionsMatchRefusalReasons(t *testing.T) {
	known := []string{"incomplete-evidence", "invalid-delta", "harness-changed", "test-deleted", "no-test-change", "uncertain",
		"candidate-failed", "no-cross-report", "regression", "no-failing-test", "baseline-failing", SecretRefusal, "candidate-analysis",
		"out-of-publication-scope", "delta-too-large", "already-satisfied"}
	for _, reason := range known {
		if !refusalReason(reason) || !slices.Contains(store.VerificationDecisions, reason) {
			t.Fatal("decision set differs", reason)
		}
	}
	if len(store.VerificationDecisions) != len(known) {
		t.Fatal("store decision set has extra entries")
	}
	for _, reason := range store.VerificationDecisions {
		if !refusalReason(reason) {
			t.Fatal("store names an unknown reason", reason)
		}
	}
}

// The store's closed infrastructure decision set (schemas 69 and 74) is
// exactly the set of reasons repositorytests.InfrastructureReason names.
func TestStoreInfrastructureDecisionsMatchTheRules(t *testing.T) {
	if !slices.Equal(store.VerificationInfrastructureDecisions, []string{repositorytests.CandidateDependenciesUnavailable,
		repositorytests.VerificationTimeout, repositorytests.VerificationOutOfMemory}) {
		t.Fatal("infrastructure decision set differs", store.VerificationInfrastructureDecisions)
	}
	for _, reason := range store.VerificationInfrastructureDecisions {
		if !repositorytests.InfrastructureReason(reason) || refusalReason(reason) || slices.Contains(store.VerificationDecisions, reason) {
			t.Fatal("an infrastructure decision is also a refusal", reason)
		}
	}
}

type stopCall struct{ reason, decision string }

type fakeStopper struct {
	calls []stopCall
	fail  int // the number of first calls that fail
}

func (f *fakeStopper) StopVerificationWithDecision(_ context.Context, _ store.VerificationClaim, reason, decision string) error {
	f.calls = append(f.calls, stopCall{reason, decision})
	if len(f.calls) <= f.fail {
		return errors.New("lapsed")
	}
	return nil
}

// The controller's plain stop passes the decide reason to the store with a
// decision refusal, and falls back to an uncertain stop without one.
func TestStopVerificationPassesTheDecisionToTheStore(t *testing.T) {
	for name, c := range map[string]struct {
		reason  string
		refused DecisionError
		fail    int
		want    []stopCall
	}{
		"refusal":           {"comparison-failed", DecisionError{Reason: "no-test-change"}, 0, []stopCall{{"comparison-failed", "no-test-change"}}},
		"lapsed refusal":    {"comparison-failed", DecisionError{Reason: "candidate-failed"}, 1, []stopCall{{"comparison-failed", "candidate-failed"}, {"uncertain", ""}}},
		"uncertain":         {"uncertain", DecisionError{}, 0, []stopCall{{"uncertain", ""}}},
		"uncertain refused": {"uncertain", DecisionError{}, 1, []stopCall{{"uncertain", ""}}},
		// An infrastructure stop whose decision is refused (a lapsed claim,
		// or a schema before 69) is still recorded, as a plain uncertain stop.
		"infrastructure":         {"uncertain", DecisionError{Reason: repositorytests.CandidateDependenciesUnavailable}, 0, []stopCall{{"uncertain", repositorytests.CandidateDependenciesUnavailable}}},
		"refused infrastructure": {"uncertain", DecisionError{Reason: repositorytests.CandidateDependenciesUnavailable}, 1, []stopCall{{"uncertain", repositorytests.CandidateDependenciesUnavailable}, {"uncertain", ""}}},
	} {
		f := &fakeStopper{fail: c.fail}
		stopVerification(context.Background(), f, store.VerificationClaim{}, c.reason, c.refused)
		if !slices.Equal(f.calls, c.want) {
			t.Fatal(name, f.calls)
		}
	}
}
