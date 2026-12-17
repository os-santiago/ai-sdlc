package execution

import (
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// The reviewed model policy admits the 64-call cap (#1003; 48 under #968)
// with 64 calls' worth of request and response bytes, and nothing beyond it.
func TestModelPolicyBoundsAtTheCallCap(t *testing.T) {
	top := ModelPolicy{Limits: store.ModelLimits{Calls: 64, InputBytes: 8388608, OutputBytes: 16777216}, ResponseLimit: 262144}
	if !top.valid() {
		t.Fatal("the 64-call policy was refused")
	}
	for name, mutate := range map[string]func(*ModelPolicy){
		"65 calls":     func(p *ModelPolicy) { p.Limits.Calls = 65 },
		"input bytes":  func(p *ModelPolicy) { p.Limits.InputBytes++ },
		"output bytes": func(p *ModelPolicy) { p.Limits.OutputBytes++ },
	} {
		p := top
		mutate(&p)
		if p.valid() {
			t.Fatal("above the cap accepted:", name)
		}
	}
	// 64 calls with a repair: the first attempt gets 48 calls (the profile's
	// 64 SCC steps) and the reserve 16, a quarter of the cap (unchanged
	// formula).
	first, reserve := store.FirstAttemptLimits(top.Limits, top.ResponseLimit, true), store.RepairReserve(top.Limits, top.ResponseLimit)
	if first != (store.ModelLimits{Calls: 48, InputBytes: 6291456, OutputBytes: 12582912}) || reserve.Calls != 16 {
		t.Fatal("reserve at 64", first, reserve)
	}
}
