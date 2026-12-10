package store

import (
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/releasing"
)

// browserRuntime is the runtime check of the browser gate, its history
// reader and its cleanup: exact off OpenShift, the rollout's CRI-O digest
// only under the profile.
func TestBrowserRuntimeAcceptsTheCRIOIdentityOnlyUnderTheProfile(t *testing.T) {
	saved := releasing.PlatformOpenShift
	t.Cleanup(func() { releasing.PlatformOpenShift = saved })
	pin := "sha256:" + strings.Repeat("a", 64)
	crio := "sha256:" + strings.Repeat("c", 64)
	for _, openShift := range []bool{false, true} {
		releasing.PlatformOpenShift = openShift
		if !browserRuntime(pin, "registry.example/console@"+pin, pin) {
			t.Error("containerd identity refused", openShift)
		}
		if browserRuntime(crio, "registry.example/console@"+crio, pin) != openShift {
			t.Error("CRI-O identity", openShift)
		}
		// The request must name the digest the rollout reports, and the
		// rollout must report a well-formed one.
		if browserRuntime(pin, "registry.example/console@"+crio, pin) != openShift {
			t.Error("pin named for a CRI-O rollout", openShift)
		}
		if browserRuntime("sha256:"+strings.Repeat("e", 64), "registry.example/console@"+crio, pin) {
			t.Error("a digest the rollout does not report is accepted", openShift)
		}
		if browserRuntime(pin, "registry.example/console@sha256:bad", pin) || browserRuntime(crio, crio, pin) {
			t.Error("a malformed imageID is accepted", openShift)
		}
	}
}
