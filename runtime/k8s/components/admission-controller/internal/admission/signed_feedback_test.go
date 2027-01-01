package admission

import (
	"context"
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

// The signed admission records the feedback comment in its own transaction:
// once per issue content revision, only for a decision the author can act
// on, never for an ineligible issue, only while the feature is enabled, and
// a journal failure never blocks or changes the decision.
func TestSignedAdmissionJournalsFeedbackOncePerRevision(t *testing.T) {
	f := testsupport.New(t)
	ctx := context.Background()
	passwords := map[string]string{}
	for role := range f.Material.Identities {
		passwords[role] = strings.ReplaceAll(role, "-", "_") + strings.Repeat("q", 40)
	}
	provision := func(enabled bool) {
		t.Helper()
		if err := f.Admin.ProvisionRolesForAdmissionFeedback(ctx, passwords, "verification", true, true, false, false, false, false, false, false, enabled); err != nil {
			t.Fatal(err)
		}
	}
	provision(true)
	t.Cleanup(func() { _ = f.Admin.ProvisionRoles(context.Background(), passwords) })
	if _, err := f.Admin.Pool.Exec(`TRUNCATE admission_feedback`); err != nil {
		t.Fatal(err)
	}
	enabled := true
	feedbackEnabled = func() bool { return enabled }
	t.Cleanup(func() { feedbackEnabled = bootstrap.AdmissionFeedbackEnabled })
	component := f.Components["admission-controller"]
	in := delivery.Inbox{DB: component.DB, Target: "admission-controller"}
	effect := signedEffect(component, f.Config, contract.Default())
	long := strings.Repeat("Document the supported local setup and its observable behavior. ", 3)
	snapshot := func(generation int64, eligible bool, body string) intake.Snapshot {
		s := f.Snapshot(generation, eligible)
		s.Issue.Body = body
		s.Revision = s.ContentRevision()
		return s
	}
	apply := func(s intake.Snapshot) {
		t.Helper()
		envelope := f.Envelope(t, "intake", s.ID(), "admit-issue", "/internal/admit-issue", s)
		if _, _, err := in.Accept(ctx, f.Material.Policy, envelope, "admit-issue", http.MethodPost, "/internal/admit-issue", time.Now(), effect); err != nil {
			t.Fatal(err)
		}
	}
	decision := func(generation string) string {
		t.Helper()
		var d string
		if err := f.Admin.Pool.QueryRow(`SELECT decision FROM admissions WHERE issue_revision LIKE '%:'||$1`, generation).Scan(&d); err != nil {
			t.Fatal(err)
		}
		return d
	}
	rows := func() int { t.Helper(); return f.Count(t, `SELECT count(*) FROM admission_feedback`) }

	// Hand-written "## Acceptance" with prose only: no criteria. The issue
	// names no module either, so the row also holds that advisory (#1340).
	missing := long + "\n## Acceptance\nThe setup should be documented.\n"
	apply(snapshot(1, true, missing))
	if decision("1") != "needs-clarification" || rows() != 1 ||
		f.Count(t, `SELECT count(*) FROM admission_feedback WHERE decision='needs-clarification' AND codes='acceptance-criteria-missing,module-not-named' AND state='pending' AND generation=1`) != 1 {
		t.Fatal("feedback not journaled for a needs-clarification decision")
	}
	// The same revision evaluated again adds nothing.
	apply(snapshot(2, true, missing))
	if decision("2") != "needs-clarification" || rows() != 1 {
		t.Fatal("feedback journaled twice for one revision")
	}
	// A closed issue is rejected but never commented.
	apply(snapshot(3, false, missing))
	if decision("3") != "rejected" || rows() != 1 {
		t.Fatal("ineligible issue commented")
	}
	// A tolerated heading with a bullet list is admitted: the tolerant
	// heading still requires the list.
	apply(snapshot(4, true, long+"\n## Acceptance Criteria:\n- The local setup is documented.\n"))
	if decision("4") != "accepted" || rows() != 1 {
		t.Fatal("tolerant heading not admitted", decision("4"))
	}
	// Disabled: nothing is journaled.
	enabled = false
	apply(snapshot(5, true, long+"\n## Acceptance criteria\n"))
	if decision("5") != "needs-clarification" || rows() != 1 {
		t.Fatal("feedback journaled while disabled")
	}
	// Enabled without the journal grants: the decision is still recorded and
	// handed on, and no feedback is.
	enabled = true
	provision(false)
	apply(snapshot(6, true, long+"\n## AC\n"))
	if decision("6") != "needs-clarification" || rows() != 1 || f.Count(t, `SELECT generation FROM admission_heads`) != 6 {
		t.Fatal("journal failure changed the decision")
	}
	// Readiness (#1340): a contradiction refuses, and the journal row holds
	// the blocking code and the advisory one, in display order.
	provision(true)
	apply(snapshot(7, true, long+"\n## Acceptance criteria\n- Opening the setup returns 200.\n- Opening the setup returns 204.\n"))
	if decision("7") != "needs-clarification" || rows() != 2 ||
		f.Count(t, `SELECT count(*) FROM admission_feedback WHERE codes='criteria-contradictory,module-not-named' AND state='pending' AND generation=7`) != 1 {
		t.Fatal("readiness feedback not journaled with its advisory")
	}
}
