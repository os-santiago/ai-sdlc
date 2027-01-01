package admission

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/contract"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/delivery"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/intake"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/platform/bootstrap"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/testsupport"
)

// An admission-only revision (issue #1355: the intake recorded it while
// another issue's lane holds the repository) is decided exactly as any
// revision, in the same signed hand-off: a refusal is recorded and its
// feedback comment journaled at once, and the decision handed to planning
// keeps the mark, so planning never dispatches it.
func TestAdmissionOnlyRevisionIsRefusedWithFeedbackAtOnce(t *testing.T) {
	f := testsupport.New(t)
	ctx := context.Background()
	passwords := map[string]string{}
	for role := range f.Material.Identities {
		passwords[role] = strings.ReplaceAll(role, "-", "_") + strings.Repeat("q", 40)
	}
	if err := f.Admin.ProvisionRolesForAdmissionFeedback(ctx, passwords, "verification", true, true, false, false, false, false, false, false, true); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Admin.ProvisionRoles(context.Background(), passwords) })
	if _, err := f.Admin.Pool.Exec(`TRUNCATE admission_feedback`); err != nil {
		t.Fatal(err)
	}
	feedbackEnabled = func() bool { return true }
	t.Cleanup(func() { feedbackEnabled = bootstrap.AdmissionFeedbackEnabled })
	component := f.Components["admission-controller"]
	in := delivery.Inbox{DB: component.DB, Target: "admission-controller"}
	s := f.Snapshot(1, true)
	s.Issue.Body = strings.Repeat("Document the supported local setup and its observable behavior. ", 3) + "\n## Acceptance\nThe setup should be documented.\n"
	s.Revision = s.ContentRevision()
	s.AdmissionOnly = true
	envelope := f.Envelope(t, "intake", s.ID(), "admit-issue", "/internal/admit-issue", s)
	if _, _, err := in.Accept(ctx, f.Material.Policy, envelope, "admit-issue", http.MethodPost, "/internal/admit-issue", time.Now(), signedEffect(component, f.Config, contract.Default())); err != nil {
		t.Fatal(err)
	}
	if f.Count(t, `SELECT count(*) FROM admissions WHERE decision='needs-clarification'`) != 1 ||
		f.Count(t, `SELECT count(*) FROM admission_feedback WHERE decision='needs-clarification' AND state='pending' AND generation=1`) != 1 {
		t.Fatal("an admission-only revision was not refused with feedback at once")
	}
	var payload []byte
	if err := f.Admin.Pool.QueryRow(`SELECT payload FROM authorized_outbox WHERE producer='admission-controller' AND operation='plan-admission'`).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	var decision intake.Admission
	if err := json.Unmarshal(payload, &decision); err != nil || !decision.Snapshot.AdmissionOnly || decision.Decision != "needs-clarification" {
		t.Fatal("the planning hand-off lost the admission-only mark", decision.Snapshot.AdmissionOnly, decision.Decision, err)
	}
}
