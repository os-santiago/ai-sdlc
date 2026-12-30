package executor

import (
	"encoding/json"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// The launcher refuses a verification repair whose profile lacks the
// verificationRepair opt-in before any workspace effect.
func TestLauncherRefusesAVerificationRepairWithoutItsOptIn(t *testing.T) {
	for _, opted := range []bool{true, false} {
		p := profileFixture()
		p.MaxRepairs, p.VerificationRepair = 1, opted
		raw, _ := json.Marshal(p)
		a := Assignment{Attempt: 2, Repair: verificationRepairAssignment(), ProfileSHA256: workspacebundle.Digest(raw)}
		if _, err := launchProfile(a, raw); (err == nil) != opted {
			t.Fatal("launcher verification repair", opted, err)
		}
		review := Assignment{Attempt: 2, Repair: repairAssignment(), ProfileSHA256: workspacebundle.Digest(raw)}
		if _, err := launchProfile(review, raw); err != nil {
			t.Fatal("launcher review repair", err)
		}
	}
}
