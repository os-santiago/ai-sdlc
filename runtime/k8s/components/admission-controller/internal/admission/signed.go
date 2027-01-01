package admission

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"slices"
	"strconv"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/admissionfeedback"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/contract"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/delivery"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/intake"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/normalizedevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/platform/bootstrap"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/platform/service"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/scopefit"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

func SignedRoutes(component *bootstrap.Component, config intake.Config, trusted contract.Contract) service.RouteRegistrar {
	return func(mux *http.ServeMux) {
		in := delivery.Inbox{DB: component.DB, Target: "admission-controller"}
		mux.Handle("POST /internal/admit-issue", in.Handler(component.Authority, "admit-issue", "/internal/admit-issue", signedEffect(component, config, trusted)))
	}
}
func signedEffect(component *bootstrap.Component, config intake.Config, trusted contract.Contract) delivery.Effect {
	return func(ctx context.Context, tx *sql.Tx, receipt authority.Receipt, raw []byte) ([]byte, error) {
		var snapshot intake.Snapshot
		if authority.DecodeStrict(raw, &snapshot) != nil || snapshot.Validate(config) != nil || snapshot.ID() != receipt.ID || snapshot.Repository != receipt.Repository {
			return nil, errors.New("invalid intake binding")
		}
		policy, identity, err := component.Authority()
		if err != nil {
			return nil, err
		}
		if snapshot.AuthorityRevision != policy.Revision() || (policy.Autonomy != "shadow" && !bootstrap.CandidateAutonomy(policy)) {
			return nil, errors.New("stale intake authority")
		}
		advanced, err := store.AdvanceIssue(ctx, tx, "admission-controller", snapshot.Repository, snapshot.Issue.Number, snapshot.Generation, receipt.ID, raw)
		if err != nil {
			return nil, err
		}
		if !advanced {
			return []byte(`{"ignored":"superseded"}`), nil
		}
		p := PolicyFromContract(trusted)
		p.RequireAuthorizedAdmission = true
		result := EvaluateInScope(Issue{Repository: snapshot.Repository, Number: snapshot.Issue.Number, Revision: snapshot.Revision, Title: snapshot.Issue.Title, Body: snapshot.Issue.Body, AcceptanceCriteria: normalizedevent.ExtractAcceptanceCriteria(snapshot.Issue.Body), RequestedBy: snapshot.Issue.User.Login, AuthorizedBy: snapshot.AuthorizedActor.Login}, p, boundScope(snapshot.Repository, policy.ProjectSHA256))
		if !snapshot.Eligible {
			result.Decision = Rejected
			result.Reasons = []string{"Issue is closed or its current admission authorization was withdrawn."}
			result.Codes = []string{string(admissionfeedback.Ineligible)}
			result.Warnings, result.WarningCodes = nil, nil
		}
		decision := intake.Admission{Snapshot: snapshot, Decision: string(result.Decision), Risk: result.Risk, Reasons: result.Reasons, RequiredGates: result.RequiredGates, PolicyVersion: result.PolicyVersion}
		if err := decision.Validate(config); err != nil {
			return nil, err
		}
		if err := store.UpsertAdmission(ctx, tx, store.AdmissionRecord{Repository: snapshot.Repository, IssueNumber: snapshot.Issue.Number, IssueRevision: snapshot.Revision + ":" + strconv.FormatInt(snapshot.Generation, 10), Decision: decision.Decision, Risk: decision.Risk, PolicyVersion: decision.PolicyVersion, Reasons: decision.Reasons, RequiredGates: decision.RequiredGates, CorrelationID: snapshot.ID()}); err != nil {
			return nil, err
		}
		if feedbackEnabled() {
			if err := recordFeedbackIsolated(ctx, tx, snapshot, result); err != nil {
				return nil, err
			}
		}
		payload, err := json.Marshal(decision)
		if err != nil {
			return nil, err
		}
		if err := delivery.Append(ctx, tx, policy, identity, decision.ID(), "plan-admission", payload); err != nil {
			return nil, err
		}
		return json.Marshal(map[string]any{"decision": decision.Decision, "generation": snapshot.Generation})
	}
}

// boundScope is the publication scope of the manifest the current policy
// binds for the repository (the digest-checked manifest Authority just
// loaded, or a built-in reference), or nil when none is bound: scope fit
// then does not run.
func boundScope(repository, projectSHA256 string) *scopefit.Scope {
	manifest, ok := project.Bound(repository, projectSHA256)
	if !ok {
		return nil
	}
	scope, ok := scopefit.FromManifest(manifest)
	if !ok {
		return nil
	}
	return &scope
}

// feedbackEnabled is the installation option (a variable only so the signed
// contract test can enable it without the full verification authority).
var feedbackEnabled = bootstrap.AdmissionFeedbackEnabled

// recordFeedbackIsolated records feedback under a savepoint: a journal
// failure (for example grants not provisioned yet) is logged and rolled back
// to the savepoint, so feedback never blocks or changes the admission
// decision. Only a failure to manage the savepoint itself fails the
// transaction.
func recordFeedbackIsolated(ctx context.Context, tx *sql.Tx, snapshot intake.Snapshot, result Result) error {
	if _, err := tx.ExecContext(ctx, `SAVEPOINT admission_feedback`); err != nil {
		return err
	}
	if _, err := recordFeedback(ctx, tx, snapshot, result); err != nil {
		log.Printf("admission feedback not recorded for issue %d", snapshot.Issue.Number)
		_, err = tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT admission_feedback`)
		return err
	}
	_, err := tx.ExecContext(ctx, `RELEASE SAVEPOINT admission_feedback`)
	return err
}

// recordFeedback journals the issue comment for a decision the issue author
// can act on, in the decision's own transaction (docs/operations/
// admission-feedback.md). An ineligible snapshot (closed issue, withdrawn
// label or authorization) is never commented. The journal keeps one comment
// per issue content revision; it holds only the fixed codes: the blocking
// codes and the advisory readiness codes, which the comment lists apart.
func recordFeedback(ctx context.Context, tx *sql.Tx, snapshot intake.Snapshot, result Result) (bool, error) {
	if !snapshot.Eligible || !admissionfeedback.Commented(string(result.Decision)) {
		return false, nil
	}
	codes, err := admissionfeedback.Normalize(append(slices.Clone(result.Codes), result.WarningCodes...))
	if err != nil {
		// Advisories never cost the author the comment: past the code
		// bound, only the blocking codes are journaled.
		codes, err = admissionfeedback.Normalize(result.Codes)
	}
	if err != nil || slices.Contains(codes, string(admissionfeedback.Ineligible)) {
		return false, errors.New("invalid admission feedback")
	}
	if _, err := admissionfeedback.Body(string(result.Decision), codes); err != nil {
		return false, errors.New("invalid admission feedback")
	}
	return store.RecordAdmissionFeedback(ctx, tx, store.AdmissionFeedback{Repository: snapshot.Repository, IssueNumber: snapshot.Issue.Number,
		Revision: snapshot.Revision, Generation: snapshot.Generation, Decision: string(result.Decision), Codes: codes, Reasons: result.Reasons})
}
