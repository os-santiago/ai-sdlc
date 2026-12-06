package executor

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The generator's model-call timeouts form one chain for every reviewed call
// window W (docs/operations/executor-failure-diagnostics.md, #1016):
//
//	gateway budget (<= W - 20 s, installer and worker admission)
//	  < broker cut-off (W - 15 s before the mailbox stops waiting)
//	  < mailbox window (W)
//	  < SCC's attempt and connect timeouts (W + 15 s)
//
// SCC therefore never abandons (and retries) a call the broker may still
// complete: a call ends at the broker or the mailbox first, never at SCC.
func TestSCCOutwaitsTheMailboxWindowForEveryCallWindow(t *testing.T) {
	for _, window := range []int{0, 60, 170, 250, 300, 330, 600} {
		p := profileFixture()
		p.MaxSeconds, p.CallSeconds = 900, window
		limit := p.CallWindow()
		var config struct {
			Model map[string]any `json:"model"`
		}
		if json.Unmarshal(SCCToolConfiguration(p, nil, nil), &config) != nil {
			t.Fatal("configuration")
		}
		env := launchEnvironment(p, nil, WorkspaceDirectory)
		if window == 0 {
			// The default 60 s window keeps SCC's own defaults (identical workloads).
			if _, ok := config.Model["timeout"]; ok || slices.ContainsFunc(env, func(v string) bool { return strings.HasPrefix(v, "SC_PROVIDER_CONNECT_TIMEOUT_MS=") }) {
				t.Fatal("default workload changed")
			}
			continue
		}
		wait := time.Duration(config.Model["timeout"].(float64)) * time.Millisecond
		if wait != limit+15*time.Second || !slices.Contains(env, "SC_PROVIDER_CONNECT_TIMEOUT_MS="+strconv.FormatInt(wait.Milliseconds(), 10)) {
			t.Fatal("SCC timeouts", window, wait)
		}
		if brokerCutoff := limit - 15*time.Second; !(brokerCutoff < limit && limit < wait) {
			t.Fatal("timeout chain out of order", window)
		}
	}
}
