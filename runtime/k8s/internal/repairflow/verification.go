package repairflow

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/delivery"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/execution"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/failuresummary"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repair"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repositorytests"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/verification"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/verificationflow"
)

// Verification repair (docs/operations/verification-repair.md): one bounded
// repair derived from a "candidate-failed" verification refusal, or from a
// missing-tests refusal ("no-test-change", "no-failing-test") with fixed
// feedback instead of a summary. It reuses
// review repair's authority edge (the repair-candidate and stop-rejected-work
// operations), reservation, lineage, child allowance and closure; only the
// trigger, the evidence binding and the feedback differ.

// verificationEnabled is the generation profile's opt-in: a repair budget
// (maxRepairs 1, or the per-kind 2) and verificationRepair, bound into the
// original signed generation.
func verificationEnabled(in Inputs) bool {
	profile, e := executor.ParseProfile(in.Profile, authority.Digest(in.Profile))
	return e == nil && profile.RepairAllowed() && profile.VerificationRepair
}

// testReport returns the manifest the policy binds (with a verification)
// and whether its verification has a per-test (JUnit) report. Without one,
// nothing deterministic can detect a weakened test, so no repair is derived.
// Callers read the repair's CI tools from this same manifest
// (execution.ToolSpecOf), so the call floor and the report come from one read.
func testReport(repository string, p authority.Policy) (project.Manifest, bool, bool) {
	m, ok := project.Bound(repository, p.ProjectSHA256)
	if !ok || m.Verification == nil {
		return project.Manifest{}, false, false
	}
	return m, m.Verification.Result.JUnitPath != "", true
}

// VerificationHandoff runs only in the verifier's bounded reconciler, after
// verification cleanup. It decides once per refusal fact: a signed
// references-only command, or a terminal outcome with a signed rejection
// fact. A refusal of a repaired candidate is terminal once its repair
// budget is spent (childChain: one repair, or one per kind under maxRepairs 2).
//
// Every error names its bounded stage (FailureStage).
func VerificationHandoff(ctx context.Context, db *store.DB, load Loader) (bool, error) {
	if db == nil || load == nil {
		return false, staged("configuration", repair.ErrRepair)
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	in, e := load(ctx)
	if e != nil || in.Identity.Role != "verifier" {
		return false, staged("configuration", repair.ErrRepair)
	}
	stopID, reason, child, e := db.NextVerificationRejectedStop(ctx, in.Policy.Repository)
	if e != nil {
		return false, staged("verification-refusal-read", e)
	}
	if stopID != "" {
		f, e := db.ReadVerificationRefusal(ctx, stopID)
		if e != nil {
			return false, staged("verification-refusal-read", e)
		}
		request, e := db.ReadVerification(ctx, stopID)
		if e != nil {
			return false, staged("verification-refusal-read", e)
		}
		parent, e := db.ReadVerificationCandidate(ctx, request.CandidateID)
		if e != nil {
			return false, staged("verification-refusal-read", e)
		}
		_, e = verificationStopHandoff(ctx, db, load, in, f, parent.WorkItem, reason, child, false)
		return false, staged("verification-stop-record", e)
	}
	f, e := db.NextVerificationRefusal(ctx, in.Policy.Repository)
	if e != nil || f.VerificationID == "" {
		return false, staged("verification-refusal-read", e)
	}
	request, e := db.ReadVerification(ctx, f.VerificationID)
	if e != nil {
		return false, staged("verification-refusal-read", e)
	}
	parent, e := db.ReadVerificationCandidate(ctx, request.CandidateID)
	if e != nil {
		return false, staged("verification-refusal-read", e)
	}
	terminal := func(reason string) (bool, error) {
		_, e := verificationStopHandoff(ctx, db, load, in, f, parent.WorkItem, reason, "", true)
		return false, staged("verification-stop-record", e)
	}
	if !verificationEnabled(in) {
		return terminal("not-authorized")
	}
	var original execution.Command
	if authority.DecodeStrict(parent.Payload, &original) != nil || original.WorkItemID != parent.WorkItem {
		return terminal("stale")
	}
	// A repaired candidate or an external review child never derives
	// another repair, except a review repair's child under the per-kind
	// budget (childChain): its repair budget is otherwise spent.
	lineage, found, e := db.ReadRepairChild(ctx, parent.Record.RequestID)
	if e != nil {
		return false, staged("verification-refusal-read", e)
	}
	profile, e := executor.ParseProfile(in.Profile, authority.Digest(in.Profile))
	if e != nil {
		return terminal("not-authorized")
	}
	if _, ok := childChain(profile, original, lineage, found, true); !ok || original.ID() != parent.Record.RequestID {
		return terminal("terminal-rejection")
	}
	if !time.UnixMilli(original.ExpiresAt).After(time.Now()) {
		return terminal("expired")
	}
	if original.ProfileSHA256 != authority.Digest(in.Profile) {
		return terminal("stale")
	}
	var signed authority.Receipt
	if authority.DecodeStrict(request.Receipt, &signed) != nil || authority.Digest(request.Payload) != request.PayloadDigest || request.PayloadDigest != f.PayloadDigest {
		return terminal("stale")
	}
	verified, e := verification.Verify(in.Policy, signed, request.Payload, time.Now())
	if e != nil {
		if !request.ExpiresAt.After(time.Now()) {
			return terminal("expired")
		}
		return terminal("stale")
	}
	if verified.ID() != f.VerificationID || verified.CandidateID != parent.Record.RequestID || verification.MatchLedger(verified, parent) != nil ||
		verified.WorkItemID != original.WorkItemID || verified.Generation != original.Generation || verified.IssueNumber != original.IssueNumber {
		return terminal("stale")
	}
	manifest, report, ok := testReport(verified.Repository, in.Policy)
	if !ok {
		return terminal("stale")
	} else if !report {
		return terminal("no-test-report")
	}
	allowance, e := db.ReadRepairAllowance(ctx, original.WorkItemID, original.ID(), parent.Record.AllocationID, original.Attempt)
	if e != nil {
		if errors.Is(e, store.ErrRepairExhausted) {
			return terminal("exhausted")
		}
		if errors.Is(e, store.ErrRepairExpired) {
			return terminal("expired")
		}
		// Unobservable capacity is never exhaustion: retried next cycle.
		return false, staged("repair-allowance-unavailable", e)
	}
	if !enoughCalls(profile, execution.ToolSpecOf(manifest), allowance) {
		return terminal("exhausted")
	}
	c := repair.Command{Version: repair.VerificationVersion, Repository: original.Repository, WorkItemID: original.WorkItemID, AuthorityRevision: in.Policy.Revision(),
		Reference: repair.Reference{ParentCandidateID: parent.Record.RequestID, VerificationID: f.VerificationID, FailureSHA256: f.FailureDigest,
			ParentTreeSHA256: parent.Record.CandidateTreeSHA256, OriginalTreeSHA256: parent.Record.SourceTreeSHA256},
		ExpiresAt: min(original.ExpiresAt, verified.ExpiresAt, allowance.ExpiresAt.UnixMilli())}
	if !c.Reference.Valid() {
		return terminal("stale")
	}
	raw, _ := json.Marshal(c)
	sealed, e := in.Identity.Seal(in.Policy, c.ID(), "repair-candidate", raw)
	if e != nil {
		return false, staged("repair-command", repair.ErrRepair)
	}
	if _, e = repair.VerifyVerification(in.Policy, sealed, raw, time.Now()); e != nil {
		return false, staged("repair-command", e)
	}
	e = db.WithTx(ctx, func(tx *sql.Tx) error {
		if e := store.RecordVerificationRepairHandoff(ctx, tx, f.VerificationID, c.WorkItemID, f.FailureDigest, "forwarded", raw); e != nil {
			return e
		}
		if e := delivery.Append(ctx, tx, in.Policy, in.Identity, c.ID(), "repair-candidate", raw); e != nil {
			return e
		}
		// Recheck after the unique/outbox waits. The orchestrator repeats
		// every check and locks capacity before deriving execution.
		latest, e := load(ctx)
		if e != nil || !sameInputs(in, latest) || !verificationEnabled(latest) {
			return repair.ErrRepair
		}
		_, e = repair.VerifyVerification(latest.Policy, sealed, raw, time.Now())
		return e
	})
	return e == nil, staged("repair-handoff-record", e)
}

func verificationStopHandoff(ctx context.Context, db *store.DB, load Loader, in Inputs, f store.VerificationRefusal, work, reason, child string, newOutcome bool) (bool, error) {
	s := repair.VerificationStop{Version: repair.VerificationStopVersion, Repository: in.Policy.Repository, WorkItemID: work, VerificationID: f.VerificationID,
		FailureSHA256: f.FailureDigest, Reason: reason, UnstartedChildID: child}
	raw, _ := json.Marshal(s)
	sealed, e := in.Identity.Seal(in.Policy, s.ID(), "stop-rejected-work", raw)
	if e != nil {
		return false, repair.ErrRepair
	}
	e = db.WithTx(ctx, func(tx *sql.Tx) error {
		if newOutcome {
			if e := store.RecordVerificationRepairHandoff(ctx, tx, s.VerificationID, s.WorkItemID, s.FailureSHA256, reason, nil); e != nil {
				return e
			}
		}
		if e := store.RecordVerificationRejectedStop(ctx, tx, s, raw); e != nil {
			return e
		}
		if e := delivery.Append(ctx, tx, in.Policy, in.Identity, s.ID(), "stop-rejected-work", raw); e != nil {
			return e
		}
		latest, e := load(ctx)
		if e != nil || !sameInputs(in, latest) {
			return repair.ErrRepair
		}
		_, e = repair.VerifyVerificationStop(latest.Policy, sealed, raw)
		return e
	})
	return e == nil, e
}

// verificationSummary reads the forwarded refusal's failure record through
// the only read path, for the verification and payload digest the caller
// authenticated, parses it, requires the reference's digest and filters it
// again with the current manifest's secret literals (dropping, never
// rewriting). The result is the refusal's reason and the canonical summary
// the child reads: for a missing-tests refusal, exactly the empty summary
// (ParseFailureRecord refuses any other), so its child gets only the fixed
// feedback its reason selects; for a candidate-analysis refusal, its
// analysis summary (repair.SummaryShape, issue #1872).
func verificationSummary(ctx context.Context, tx *sql.Tx, id, payloadDigest, failureDigest string, v project.Verification) (string, []byte, error) {
	record, digest, e := store.ReadVerificationFailureTx(ctx, tx, id, payloadDigest)
	if e != nil || digest != failureDigest {
		return "", nil, repair.ErrRepair
	}
	parsed, e := verificationflow.ParseFailureRecord(record, id, payloadDigest)
	if e != nil || (!repair.SummaryRefusal(parsed.Reason) && !repair.FixedFeedbackRefusal(parsed.Reason)) {
		return "", nil, repair.ErrRepair
	}
	summary := repositorytests.FilterFailureSummary(parsed.Summary, repositorytests.SecretLiterals(v.Env))
	raw, e := json.Marshal(summary)
	if e != nil || !failuresummary.Valid(summary) || len(raw) > store.MaxVerificationRepairSummaryBytes || !repair.SummaryShape(parsed.Reason, summary) {
		return "", nil, repair.ErrRepair
	}
	return parsed.Reason, raw, nil
}

// verificationEffect is reachable only through the orchestrator's signed
// inbox (Effect routes a verification repair command here). It validates the
// original signed generation, the refused verification, the refusal fact and
// the failure record, then locks unused capacity and derives the one child.
func verificationEffect(ctx context.Context, tx *sql.Tx, load Loader, receipt authority.Receipt, raw []byte) ([]byte, error) {
	in, e := load(ctx)
	if e != nil || !validInputs(in, "orchestrator") || !verificationEnabled(in) {
		return nil, repair.ErrRepair
	}
	c, e := repair.VerifyVerification(in.Policy, receipt, raw, time.Now())
	if e != nil {
		return nil, e
	}
	refusal, e := store.ReadRepairRefusal(ctx, tx, c.Reference.VerificationID)
	if e != nil {
		return nil, e
	}
	if refusal.WorkItemID != c.WorkItemID || refusal.HandoffSHA != authority.Digest(raw) || refusal.Refusal.FailureDigest != c.Reference.FailureSHA256 ||
		refusal.Verification.CandidateID != c.Reference.ParentCandidateID {
		return nil, repair.ErrRepair
	}
	parent, e := store.ReadRepairCandidate(ctx, tx, c.Reference.ParentCandidateID)
	if e != nil {
		return nil, e
	}
	if parent.WorkItem != c.WorkItemID || parent.Record.CandidateTreeSHA256 != c.Reference.ParentTreeSHA256 || parent.Record.SourceTreeSHA256 != c.Reference.OriginalTreeSHA256 {
		return nil, repair.ErrRepair
	}
	var signed authority.Receipt
	if authority.DecodeStrict(parent.Receipt, &signed) != nil {
		return nil, repair.ErrRepair
	}
	original, e := execution.Verify(in.Policy, signed, parent.Payload, time.Now())
	// The refused signed generation names the installed profile's digest,
	// which verificationEnabled checked carries a repair budget and
	// verificationRepair: the opt-in is the original's, never a later one
	// (a repair child copies its original's digest). It is an original, or,
	// under the per-kind budget, a review repair's child (childChain);
	// "original" below is that parent generation.
	if e != nil || original.ID() != c.Reference.ParentCandidateID ||
		original.WorkItemID != c.WorkItemID || original.ProfileSHA256 != authority.Digest(in.Profile) || c.ExpiresAt > original.ExpiresAt {
		return nil, repair.ErrRepair
	}
	lineage, found, e := store.ReadRepairChildTx(ctx, tx, original.ID())
	if e != nil {
		return nil, e
	}
	chain, ok := childChain(in.Runtime.Profile, original, lineage, found, true)
	if !ok {
		return nil, repair.ErrRepair
	}
	if authority.DecodeStrict(refusal.Verification.Receipt, &signed) != nil {
		return nil, repair.ErrRepair
	}
	verified, e := verification.Verify(in.Policy, signed, refusal.Verification.Payload, time.Now())
	if e != nil || verified.ID() != c.Reference.VerificationID || verified.CandidateID != original.ID() || verification.MatchLedger(verified, parent) != nil ||
		verified.WorkItemID != original.WorkItemID || verified.Generation != original.Generation || verified.IssueNumber != original.IssueNumber ||
		verified.SourceSHA != original.SourceSHA || verified.ExpiresAt > original.ExpiresAt || c.ExpiresAt > verified.ExpiresAt {
		return nil, repair.ErrRepair
	}
	manifest, report, ok := testReport(verified.Repository, in.Policy)
	if !ok || !report {
		return nil, repair.ErrRepair
	}
	reason, summary, e := verificationSummary(ctx, tx, c.Reference.VerificationID, refusal.Verification.PayloadDigest, c.Reference.FailureSHA256, *manifest.Verification)
	if e != nil {
		return nil, e
	}
	allowance, e := store.LockRepairParent(ctx, tx, c.WorkItemID, original.ID(), parent.Record.AllocationID, original.Attempt)
	if e != nil {
		return nil, e
	}
	model, _ := json.Marshal(in.Runtime.Model)
	if allowance.ConfigurationDigest != authority.Digest(model) || allowance.OriginalLimits != in.Runtime.Model.Limits || allowance.ResponseLimit != in.Runtime.Model.ResponseLimit ||
		!enoughCalls(in.Runtime.Profile, execution.ToolSpecOf(manifest), allowance) {
		return nil, repair.ErrRepair
	}
	snapshot, e := execution.RepairSnapshot(ctx, tx, in.Policy, in.Intake, original)
	if e != nil || snapshot.Revision != verified.IssueRevision {
		return nil, repair.ErrRepair
	}
	child := original
	child.Attempt = chain.Attempt
	child.Repair = &c.Reference
	// As a review repair child, it runs in its own window
	// (execution.RepairExpiry) with the parent's unused calls and bytes;
	// deriving still requires the original, the refused verification and
	// this signed command to be valid now and after every wait below.
	child.ExpiresAt = execution.RepairExpiryFor(time.Now(), c.Repository, in.Policy.ProjectSHA256, in.Runtime.Profile.MaxSeconds)
	allowance.ExpiresAt = time.UnixMilli(child.ExpiresAt)
	payload, _ := json.Marshal(child)
	if e = store.InsertVerificationRepairReservation(ctx, tx, c.WorkItemID, c.Reference.VerificationID, c.Reference.FailureSHA256, original.ID(), parent.Record.AllocationID,
		child.ID(), store.NewID(), authority.Digest(raw), payload, allowance, reason, summary, chain); e != nil {
		return nil, e
	}
	latest, e := load(ctx)
	if e != nil || !sameInputs(in, latest) || !validInputs(latest, "orchestrator") || !verificationEnabled(latest) {
		return nil, repair.ErrRepair
	}
	if e = delivery.Append(ctx, tx, latest.Policy, latest.Identity, child.ID(), "execute-work", payload); e != nil {
		return nil, e
	}
	// All unique/FK/outbox waits precede the final issue, policy and clock checks.
	if e = store.CheckRepairReservation(ctx, tx, c.WorkItemID, child.ID(), payload); e != nil {
		return nil, e
	}
	if _, e = execution.RepairSnapshot(ctx, tx, latest.Policy, latest.Intake, original); e != nil {
		return nil, e
	}
	final, e := load(ctx)
	if e != nil || !sameInputs(in, final) || !time.UnixMilli(child.ExpiresAt).After(time.Now()) {
		return nil, repair.ErrRepair
	}
	if _, e = repair.VerifyVerification(final.Policy, receipt, raw, time.Now()); e != nil {
		return nil, e
	}
	return json.Marshal(map[string]string{"executionID": child.ID(), "state": "reserved"})
}

// verificationStopEffect closes the matching running work as failed after a
// committed verification repair rejection fact, under the same retired
// resource, issue ownership, publication and lineage checks as a review
// repair stop.
func verificationStopEffect(ctx context.Context, tx *sql.Tx, p authority.Policy, load func() (authority.Policy, error), receipt authority.Receipt, raw []byte) ([]byte, error) {
	s, e := repair.VerifyVerificationStop(p, receipt, raw)
	if e != nil {
		return nil, e
	}
	f, v, e := store.ReadRejectedVerificationRefusal(ctx, tx, s.VerificationID)
	if e != nil || f.FailureDigest != s.FailureSHA256 {
		return nil, repair.ErrRepair
	}
	var verified verification.Command
	if authority.DecodeStrict(v.Payload, &verified) != nil || verified.ID() != s.VerificationID || verified.CandidateID != v.CandidateID || verified.WorkItemID != s.WorkItemID {
		return nil, repair.ErrRepair
	}
	parent, e := store.ReadRepairCandidate(ctx, tx, v.CandidateID)
	if e != nil {
		return nil, e
	}
	var original authority.Receipt
	var c execution.Command
	// Authenticate historical generation without reopening its expiry or
	// requiring an obsolete policy revision to grant new execution.
	if authority.DecodeStrict(parent.Receipt, &original) != nil || p.VerifyReceipt(original, "worker", "execute-work", parent.Payload) != nil ||
		authority.DecodeStrict(parent.Payload, &c) != nil || c.Version != execution.Version || c.ID() != v.CandidateID || original.ID != c.ID() ||
		c.Repository != s.Repository || c.WorkItemID != s.WorkItemID || parent.WorkItem != s.WorkItemID || !f.RecordedAt.Before(time.UnixMilli(c.ExpiresAt)) {
		return nil, repair.ErrRepair
	}
	state, e := store.CloseRejectedVerificationWork(ctx, tx, s, raw, c.ID(), c.IssueNumber, c.Generation)
	if e != nil {
		return nil, e
	}
	latest, e := load()
	if e != nil || latest.Revision() != p.Revision() || ctx.Err() != nil {
		return nil, repair.ErrRepair
	}
	if state == "failed" {
		if e = store.CheckRejectedHead(ctx, tx, s.Repository, c.IssueNumber, c.Generation); e != nil {
			return nil, e
		}
	}
	if _, e = repair.VerifyVerificationStop(latest, receipt, raw); e != nil {
		return nil, e
	}
	return json.Marshal(map[string]string{"workItemID": s.WorkItemID, "state": state})
}
