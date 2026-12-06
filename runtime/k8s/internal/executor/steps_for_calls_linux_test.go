package executor

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repair"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// A first attempt's model call allocation (#955) bounds its SCC step budget
// below it: at most one model call per step plus the final answer, so the
// generation ends on its step budget (exported and captured) before the call
// ledger refuses a call.
func TestStepsForCallsStayBelowTheCallAllocation(t *testing.T) {
	for _, c := range []struct {
		name               string
		steps, calls, want int
	}{
		{"no reserve keeps the profile", 32, 0, 32},
		{"cap 64 calls, 48 for the first attempt", 64, 48, 47},
		{"48 calls, 36 for the first attempt", 48, 36, 35},
		{"upstream 32 calls, 24 for the first attempt", 32, 24, 23},
		{"upstream 24 calls, 18 for the first attempt", 24, 18, 17},
		{"bundled Codex: 24 steps, 10 of 16 calls", 24, 10, 9},
		{"profile below the allocation", 8, 24, 8},
		{"one call keeps one step", 8, 1, 1},
	} {
		got := StepsForCalls(c.steps, c.calls)
		if got != c.want || (c.calls > 1 && got+1 > c.calls) {
			t.Fatal(c.name, got)
		}
	}
	now := time.UnixMilli(1_800_000_000_000)
	p := profileFixture()
	p.MaxSteps, p.MaxRepairs = 24, 1
	first := Assignment{ModelCalls: 10, ExpiresAt: now.Add(time.Hour).UnixMilli()}
	got, ok := generationProfile(first, p, now)
	if !ok || got.MaxSteps != 9 || got.MaxSeconds != p.MaxSeconds {
		t.Fatal("first attempt profile", got.MaxSteps, ok)
	}
	if args := strings.Join(sccArguments(got, "/state/run/prompt.md", "/state"), " "); !strings.HasSuffix(args, "--max-steps "+strconv.Itoa(9)) {
		t.Fatal("SCC arguments", args)
	}
	if got, ok = generationProfile(Assignment{ExpiresAt: first.ExpiresAt}, p, now); !ok || got.MaxSteps != 24 {
		t.Fatal("first attempt without a reserve changed", got.MaxSteps)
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

// A review or verification repair child runs SCC with steps that fit its
// signed remaining calls, so a child that spends them ends on its step
// budget and is captured instead of having a reservation refused.
func TestRepairChildStepsFitItsRemainingCalls(t *testing.T) {
	now := time.UnixMilli(1_800_000_000_000)
	for _, kind := range []struct {
		name   string
		repair func() *repair.Assignment
	}{{"review", repairAssignment}, {"verification", verificationRepairAssignment}} {
		for _, c := range []struct{ steps, calls, want int }{{64, 16, 15}, {64, 64, 63}, {48, 12, 11}, {48, 48, 47}, {32, 8, 7}, {24, 6, 5}, {24, 30, 24}, {8, 1, 1}} {
			p := profileFixture()
			p.MaxSteps, p.MaxSeconds, p.MaxRepairs, p.VerificationRepair = c.steps, 900, 1, true
			r := kind.repair()
			r.RemainingCalls = c.calls
			a := Assignment{Attempt: 2, Repair: r, ExpiresAt: now.Add(time.Hour).UnixMilli()}
			got, ok := generationProfile(a, p, now)
			if !ok || got.MaxSteps != c.want {
				t.Fatal(kind.name, c, got.MaxSteps, ok)
			}
			if args := strings.Join(sccArguments(got, "/state/run/prompt.md", "/state"), " "); !strings.HasSuffix(args, "--max-steps "+strconv.Itoa(c.want)) {
				t.Fatal("SCC arguments", kind.name, args)
			}
		}
	}
}
