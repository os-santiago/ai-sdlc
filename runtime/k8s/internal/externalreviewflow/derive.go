package externalreviewflow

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
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/generatortools"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/intake"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// ErrDerive refuses an external repair derivation.
var ErrDerive = errors.New("external repair derivation denied")

// DeriveInputs are the orchestrator's current reviewed inputs.
type DeriveInputs struct {
	Policy   authority.Policy
	Identity authority.Identity
	Intake   intake.Config
	Runtime  execution.RuntimeConfig
	Profile  []byte
}

// DeriveLoader rereads reviewed configuration on every call.
type DeriveLoader func(context.Context) (DeriveInputs, error)

// InstalledDeriveLoader reads the orchestrator's reviewed mounts.
func InstalledDeriveLoader(identity func() (authority.Policy, authority.Identity, error), executionPath, intakePath string) DeriveLoader {
	return func(ctx context.Context) (DeriveInputs, error) {
		var in DeriveInputs
		if ctx.Err() != nil || identity == nil {
			return in, ErrDerive
		}
		var e error
		if in.Policy, in.Identity, e = identity(); e != nil {
			return DeriveInputs{}, e
		}
		if in.Runtime, in.Profile, e = execution.LoadRuntime(executionPath); e != nil {
			return DeriveInputs{}, e
		}
		if in.Intake, e = intake.LoadConfig(intakePath, in.Policy.Repository); e != nil {
			return DeriveInputs{}, e
		}
		return in, nil
	}
}

func validDeriveInputs(in DeriveInputs) bool {
	profile, e := executor.ParseProfile(in.Profile, authority.Digest(in.Profile))
	raw, _ := json.Marshal(in.Runtime.Profile)
	return e == nil && in.Identity.Role == "orchestrator" && in.Intake.Validate(in.Policy.Repository) == nil &&
		authority.Digest(raw) == authority.Digest(in.Profile) && authority.Digest([]byte(in.Runtime.ADev)) == profile.ADevSHA256
}

func sameDeriveInputs(a, b DeriveInputs) bool {
	x, _ := json.Marshal(a.Runtime)
	y, _ := json.Marshal(b.Runtime)
	return a.Policy.Revision() == b.Policy.Revision() && a.Identity.KeyID == b.Identity.KeyID && a.Identity.Role == b.Identity.Role &&
		a.Intake.Digest() == b.Intake.Digest() && authority.Digest(a.Profile) == authority.Digest(b.Profile) && authority.Digest(x) == authority.Digest(y)
}

// startCommand verifies the start candidate's signed generation as it was
// issued: signature, shape and authority revision under the current policy,
// at its own validity instant (it expired long before review threads appear).
// A policy change since then refuses the derivation.
func startCommand(p authority.Policy, receipt, payload []byte) (execution.Command, error) {
	var signed authority.Receipt
	var issued execution.Command
	if authority.DecodeStrict(receipt, &signed) != nil || authority.DecodeStrict(payload, &issued) != nil || issued.ExpiresAt < 1 {
		return execution.Command{}, ErrDerive
	}
	c, e := execution.Verify(p, signed, payload, time.UnixMilli(issued.ExpiresAt-1))
	if e != nil {
		return execution.Command{}, ErrDerive
	}
	return c, nil
}

// childExpiry is the expiry of a child derived at now for a round with
// deadline (milliseconds): a full generation and verification window
// (execution.RepairExpiry),
// cut by the deadline. It refuses a window that has ended, and, when the child
// is offered CI tools (a tool budget and tools, the spec its assignment
// carries: execution.ToolsFor), one the deadline cuts below one whole tool run
// plus the reserve for editing and the final answer once the child's
// generation starts (executor.RepairRoom after execution.RepairStartSeconds):
// such a child cannot finish.
func childExpiry(now time.Time, deadline int64, profile executor.Profile, tools *generatortools.Spec, startSeconds, verificationSeconds int) (int64, bool) {
	expires := min(deadline, execution.RepairExpiry(now, profile.MaxSeconds, startSeconds, verificationSeconds))
	window := time.UnixMilli(expires).Sub(now)
	if window <= 0 || !executor.RepairRoom(profile, tools, int(window/time.Second)-execution.RepairStartSeconds(startSeconds)) {
		return 0, false
	}
	return expires, true
}

// deriveExpiry is childExpiry for a child of repository under the manifest
// the policy with projectSHA256 binds: the tools its assignment carries
// (execution.ToolsFor) and its start time (execution.StartSecondsFor). A
// manifest the policy does not bind refuses, as prepare would.
func deriveExpiry(now time.Time, deadline int64, profile executor.Profile, repository, projectSHA256 string) (int64, bool) {
	tools, ok := execution.ToolsFor(repository, projectSHA256)
	if !ok {
		return 0, false
	}
	return childExpiry(now, deadline, profile, tools, execution.StartSecondsFor(repository, projectSHA256), execution.VerificationSecondsFor(repository, projectSHA256))
}

// DeriveEffect is reachable only through the orchestrator's signed inbox. It
// derives one recorded round into one child generation: it re-reads the
// round and the start candidate with its signed generation, takes the work
// item's ledger locks, inserts the child lineage and a new bounded allowance
// (the reviewed per-attempt model limits; the original's capacity is never
// transferred or refunded) and appends the signed execute-work command, then
// rechecks the reservation, the issue and its inputs after every wait.
func DeriveEffect(load DeriveLoader) delivery.Effect {
	return func(ctx context.Context, tx *sql.Tx, receipt authority.Receipt, raw []byte) ([]byte, error) {
		if load == nil {
			return nil, ErrDerive
		}
		in, e := load(ctx)
		if e != nil || !validDeriveInputs(in) {
			return nil, ErrDerive
		}
		c, e := externalreview.VerifyCommand(in.Policy, receipt, raw, time.Now())
		if e != nil {
			return nil, e
		}
		ref := c.Reference
		round, e := store.ReadExternalRepairRound(ctx, tx, ref.RoundID)
		if e != nil {
			return nil, e
		}
		var l externalreview.Lineage
		if authority.DecodeStrict(round.Lineage, &l) != nil || round.HandoffID != c.ID() || round.PublicationID != ref.PublicationID || !ref.Binds(l) ||
			round.Round != l.Round || round.FeedbackSHA256 != l.FeedbackSHA256 || !round.DeadlineAt.Equal(time.UnixMilli(l.DeadlineAt)) {
			return nil, ErrDerive
		}
		items, e := externalreview.DecodeItems(round.Items)
		if e != nil || !(externalreview.Assignment{Lineage: l, Items: items}).Valid() {
			return nil, ErrDerive
		}
		if l.Round > 1 {
			previous, e := store.ReadExternalRepairPrevious(ctx, tx, l.PublicationID, l.Round-1)
			if e != nil {
				return nil, e
			}
			if previous.State != "pushed" || previous.ResultHead != ref.ParentHeadSHA || previous.ChildRequestID != ref.StartCandidateID {
				return nil, ErrDerive
			}
		}
		start, e := store.ReadRepairCandidate(ctx, tx, ref.StartCandidateID)
		if e != nil {
			return nil, e
		}
		if start.Record.RequestID != ref.StartCandidateID || start.WorkItem != c.WorkItemID || start.Repository != c.Repository || start.Record.SourceSHA != ref.BaseSHA ||
			start.Record.CandidateTreeSHA256 != ref.StartTreeSHA256 || start.Record.SourceTreeSHA256 != ref.OriginalTreeSHA256 {
			return nil, ErrDerive
		}
		original, e := startCommand(in.Policy, start.Receipt, start.Payload)
		if e != nil || original.ID() != ref.StartCandidateID || original.WorkItemID != c.WorkItemID || original.Repository != c.Repository ||
			original.SourceSHA != ref.BaseSHA || original.ProfileSHA256 != authority.Digest(in.Profile) || original.Attempt+1 > execution.MaxExternalReviewAttempt {
			return nil, ErrDerive
		}
		attempt, config, e := store.ReadExternalRepairStart(ctx, tx, ref.StartCandidateID)
		model, _ := json.Marshal(in.Runtime.Model)
		if e != nil || attempt != original.Attempt || config != authority.Digest(model) {
			return nil, ErrDerive
		}
		if e = store.LockExternalRepairWork(ctx, tx, c.WorkItemID); e != nil {
			return nil, e
		}
		if _, e = execution.RepairSnapshot(ctx, tx, in.Policy, in.Intake, original); e != nil {
			return nil, ErrDerive
		}
		child := original
		child.Attempt = original.Attempt + 1
		child.Repair = nil
		child.ExternalReview = &ref
		var ok bool
		if child.ExpiresAt, ok = deriveExpiry(time.Now(), ref.DeadlineAt, in.Runtime.Profile, c.Repository, in.Policy.ProjectSHA256); !ok {
			return nil, ErrDerive
		}
		payload, _ := json.Marshal(child)
		reservation := store.ExternalRepairReservation{ChildRequestID: child.ID(), RoundID: ref.RoundID, WorkItemID: c.WorkItemID, StartCandidateID: ref.StartCandidateID,
			ChildAllocationID: store.NewID(), Attempt: child.Attempt, HandoffDigest: authority.Digest(raw), Payload: payload,
			Limits: in.Runtime.Model.Limits, ResponseLimit: in.Runtime.Model.ResponseLimit, ExpiresAt: time.UnixMilli(child.ExpiresAt)}
		if e = store.InsertExternalRepairReservation(ctx, tx, reservation); e != nil {
			return nil, e
		}
		latest, e := load(ctx)
		if e != nil || !sameDeriveInputs(in, latest) || !validDeriveInputs(latest) {
			return nil, ErrDerive
		}
		if e = delivery.Append(ctx, tx, latest.Policy, latest.Identity, child.ID(), "execute-work", payload); e != nil {
			return nil, e
		}
		// Every unique, foreign key and outbox wait precedes the final round,
		// issue, policy and clock checks.
		if e = store.CheckExternalRepairReservation(ctx, tx, child.ID(), payload); e != nil {
			return nil, e
		}
		if _, e = execution.RepairSnapshot(ctx, tx, latest.Policy, latest.Intake, original); e != nil {
			return nil, ErrDerive
		}
		final, e := load(ctx)
		if e != nil || !sameDeriveInputs(in, final) || !time.UnixMilli(child.ExpiresAt).After(time.Now()) {
			return nil, ErrDerive
		}
		if _, e = externalreview.VerifyCommand(final.Policy, receipt, raw, time.Now()); e != nil {
			return nil, e
		}
		return json.Marshal(map[string]string{"executionID": child.ID(), "state": "reserved"})
	}
}
