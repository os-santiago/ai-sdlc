package execution

import (
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// The reviewed model policy admits the 48-call cap (#968) with 48 calls'
// worth of request and response bytes, and nothing beyond it.
func TestModelPolicyBoundsAtTheCallCap(t *testing.T) {
	top := ModelPolicy{Limits: store.ModelLimits{Calls: 48, InputBytes: 6291456, OutputBytes: 12582912}, ResponseLimit: 262144}
	if !top.valid() {
		t.Fatal("the 48-call policy was refused")
	}
	for name, mutate := range map[string]func(*ModelPolicy){
		"49 calls":     func(p *ModelPolicy) { p.Limits.Calls = 49 },
		"input bytes":  func(p *ModelPolicy) { p.Limits.InputBytes++ },
		"output bytes": func(p *ModelPolicy) { p.Limits.OutputBytes++ },
	} {
		p := top
		mutate(&p)
		if p.valid() {
			t.Fatal("above the cap accepted:", name)
		}
	}
	// 48 calls with a repair: the first attempt gets 36 calls (35 SCC steps)
	// and the reserve 12, a quarter of the cap.
	first, reserve := store.FirstAttemptLimits(top.Limits, top.ResponseLimit, true), store.RepairReserve(top.Limits, top.ResponseLimit)
	if first != (store.ModelLimits{Calls: 36, InputBytes: 4718592, OutputBytes: 9437184}) || reserve.Calls != 12 {
		t.Fatal("reserve at 48", first, reserve)
	}
}
