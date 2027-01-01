package admission

import (
	"fmt"
	"strings"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/admissionfeedback"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/scopefit"
)

// Scope fit (spec/definition-of-ready.md RD5, issue #1338) estimates, before
// any generation, whether the issue fits one change of the repository's
// publication scope. It reads only the issue and the policy-bound project
// manifest (internal/scopefit): no model call, no repository tree, no forge
// call. Like readiness it is biased towards admitting: only strong evidence
// refuses, and a reason names only manifest modules and surfaces, never issue
// text.

// ScopeFindings returns the scope-fit findings of an issue, blocking first.
// A nil scope (no manifest bound) finds nothing.
func ScopeFindings(issue Issue, scope *scopefit.Scope) []ReadinessFinding {
	if scope == nil {
		return nil
	}
	e := scope.Estimate(scopefit.Issue{Title: issue.Title, Body: issue.Body, Criteria: issue.AcceptanceCriteria})
	var findings []ReadinessFinding
	if e.Split {
		findings = append(findings, ReadinessFinding{Code: admissionfeedback.NeedsSplit, Blocking: true,
			Reason: admissionfeedback.SplitReason(e.SplitNames)})
	}
	if e.OutOfBounds {
		findings = append(findings, ReadinessFinding{Code: admissionfeedback.ScopeOutOfBounds, Blocking: true,
			Reason: "The title or acceptance criteria name only files, or the issue declares only modules, outside the project manifest's publication scope."})
	}
	if e.SuggestSplit {
		findings = append(findings, ReadinessFinding{Code: admissionfeedback.SplitSuggested,
			Reason: fmt.Sprintf("The issue names %d modules or surfaces of the publication scope (%s); one issue per module or surface fits one change more reliably.", len(e.SuggestNames), strings.Join(e.SuggestNames, ", "))})
	}
	if e.Outside && !e.OutOfBounds {
		findings = append(findings, ReadinessFinding{Code: admissionfeedback.PathOutsideScope,
			Reason: "The issue names a file outside the project manifest's publication scope."})
	}
	return findings
}
