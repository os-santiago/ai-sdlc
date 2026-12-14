package executor

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repair"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// A generation with a call allocation keeps the profile's step budget (#957):
// the allocation is the mailbox's call limit (CallLimit), not a step clamp.
// Before, a first attempt's steps were clamped to ModelCalls-1, so an agent
// that requests 2-3 tools per model turn stopped on its step budget with
// most of its calls left: on the OpenShift beta a 64-call budget's first
// attempt ended at 47 steps after 16 of its 48 calls, and the bundled Codex
// adapter got 9 steps for 10 calls.
func TestGenerationsWithACallLimitKeepTheirSteps(t *testing.T) {
	now := time.UnixMilli(1_800_000_000_000)
	for _, c := range []struct {
		name         string
		steps, calls int
	}{
		{"no reserve", 32, 0},
		{"cap 64 calls, 48 for the first attempt", 64, 48},
		{"48 calls, 36 for the first attempt", 48, 36},
		{"upstream 32 calls, 24 for the first attempt", 32, 24},
		{"upstream 24 calls, 18 for the first attempt", 24, 18},
		{"bundled Codex: 24 steps, 10 of 16 calls", 24, 10},
		{"one call", 8, 1},
	} {
		p := profileFixture()
		p.MaxSteps, p.MaxRepairs = c.steps, 1
		first := Assignment{ModelCalls: c.calls, ExpiresAt: now.Add(time.Hour).UnixMilli()}
		got, ok := generationProfile(first, p, now)
		if !ok || got.MaxSteps != c.steps || got.MaxSeconds != p.MaxSeconds || CallLimit(first) != c.calls {
			t.Fatal(c.name, got.MaxSteps, ok, CallLimit(first))
		}
		if args := strings.Join(sccArguments(got, "/state/run/prompt.md", "/state"), " "); !strings.HasSuffix(args, "--max-steps "+strconv.Itoa(c.steps)) {
			t.Fatal("SCC arguments", c.name, args)
		}
	}
	// An external review round keeps its own allowance and no call limit.
	if CallLimit(Assignment{ExternalReview: &externalreview.Assignment{}, ModelCalls: 5}) != 0 {
		t.Fatal("external review round limited")
	}
}

// ModelCalls belongs only to a first generation attempt and stays within the
// schema bound; an assignment without it keeps its original bytes.
func TestAssignmentModelCallsIsFirstAttemptOnly(t *testing.T) {
	now := time.Now()
	parse := func(a Assignment) error {
		raw, _ := json.Marshal(a)
		_, e := ParseAssignment(raw, workspacebundle.Digest(raw), now)
		return e
	}
	a := assignmentFixture(now)
	if raw, _ := json.Marshal(a); strings.Contains(string(raw), "modelCalls") {
		t.Fatal("omitted member serialized")
	}
	for _, calls := range []int{1, 24, 36, 48, 64} {
		a.ModelCalls = calls
		if parse(a) != nil {
			t.Fatal("first attempt refused", calls)
		}
	}
	for name, mutate := range map[string]func(*Assignment){
		"above the schema": func(a *Assignment) { a.ModelCalls = 65 },
		"later attempt":    func(a *Assignment) { a.Attempt = 2 },
		"repair":           func(a *Assignment) { a.Attempt, a.Repair = 2, repairAssignment() },
	} {
		b := a
		mutate(&b)
		if parse(b) == nil {
			t.Fatal("accepted:", name)
		}
	}
	raw, _ := json.Marshal(assignmentFixture(now))
	raw = []byte(strings.Replace(string(raw), `"expiresAt"`, `"modelCalls":0,"expiresAt"`, 1))
	if _, e := ParseAssignment(raw, workspacebundle.Digest(raw), now); e == nil {
		t.Fatal("explicit zero accepted")
	}
}

// A review or verification repair child keeps the profile's steps, and its
// signed remaining calls are its call limit (CallLimit): a child that spends
// them is ended by the mailbox on its step budget and captured, instead of
// having a reservation refused.
func TestRepairChildCallLimitIsItsRemainingCalls(t *testing.T) {
	now := time.UnixMilli(1_800_000_000_000)
	for _, kind := range []struct {
		name   string
		repair func() *repair.Assignment
	}{{"review", repairAssignment}, {"verification", verificationRepairAssignment}} {
		for _, c := range []struct{ steps, calls int }{{64, 16}, {64, 64}, {48, 12}, {32, 8}, {24, 6}, {24, 30}, {8, 1}} {
			p := profileFixture()
			p.MaxSteps, p.MaxSeconds, p.MaxRepairs, p.VerificationRepair = c.steps, 900, 1, true
			r := kind.repair()
			r.RemainingCalls = c.calls
			a := Assignment{Attempt: 2, Repair: r, ModelCalls: 99, ExpiresAt: now.Add(time.Hour).UnixMilli()}
			got, ok := generationProfile(a, p, now)
			if !ok || got.MaxSteps != c.steps || CallLimit(a) != c.calls {
				t.Fatal(kind.name, c, got.MaxSteps, ok, CallLimit(a))
			}
			if args := strings.Join(sccArguments(got, "/state/run/prompt.md", "/state"), " "); !strings.HasSuffix(args, "--max-steps "+strconv.Itoa(c.steps)) {
				t.Fatal("SCC arguments", kind.name, args)
			}
		}
	}
}
