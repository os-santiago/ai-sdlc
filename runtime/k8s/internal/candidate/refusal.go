package candidate

import (
	"slices"
	"strings"
)

// Capture refusal reasons (issue #984). Each names, from a closed list, why
// the worker refused to capture an exported workspace as a candidate. They
// label the worker's stop line and metric, and the stopped execution
// request's stop reason (CaptureStopReason), which the flow console reads.
// None carries a path, content, digest or model text.
const (
	// RefusalLifecycle: the lifecycle could not capture at all (a concurrent
	// capture held it, or it was already stopped, captured or had no model).
	RefusalLifecycle = "lifecycle"
	// RefusalExportSize: the export was empty or over the wire bound.
	RefusalExportSize = "export-size"
	// RefusalBundle: the export, or a tree digest of it, did not decode.
	RefusalBundle = "bundle"
	// RefusalPreparedInput: a prepared input (the original source, the
	// assignment, the repair's starting tree or its review items) did not
	// decode.
	RefusalPreparedInput = "prepared-input"
	// RefusalClaimLapsed: the execution claim ended during the capture.
	RefusalClaimLapsed = "claim-lapsed"
	// RefusalTimeout: the capture's own bound ended within the claim.
	RefusalTimeout = "timeout"
	// RefusalCanceled: the caller canceled the capture (for example the
	// command's lifetime ended) before any bound passed.
	RefusalCanceled = "canceled"
	// RefusalProofPhase: current authority was refused, or the lifecycle was
	// not in the phase capture needs (export-ready before the insert,
	// candidate-captured after it).
	RefusalProofPhase = "proof-phase"
	// RefusalNoChange: the export's tree equals the source tree.
	RefusalNoChange = "no-change"
	// RefusalRepairUnchangedTree: a repair's net tree equals the tree it was
	// asked to change (the rejected candidate's, or an external review
	// repair's starting tree). The repair addressed nothing: the same outcome
	// as a verification repair that exits without a change, so it stops as
	// repair-no-change (repair.NoChangeStage).
	RefusalRepairUnchangedTree = "repair-unchanged-tree"
	// RefusalExternalReviewDeclaration: an external review repair's
	// declaration of the items it addressed was malformed, or named an
	// unknown or repeated item.
	RefusalExternalReviewDeclaration = "external-review-declaration"
	// RefusalExternalReviewScope: an external review repair changed a file
	// the publication does not allow outside the test harness.
	RefusalExternalReviewScope = "external-review-scope"
	// RefusalDeltaBuild: the delta could not be built, reconstructed or
	// encoded within its bounds (for example too many changes, or the export
	// is bound to another source).
	RefusalDeltaBuild = "delta-build"
	// RefusalFormatFailed: the manifest's deterministic formatter (the format
	// step, verification.format) exited nonzero on the exported candidate
	// (issue #1831): a formatter refuses a file it cannot parse, so the
	// candidate is not handed to verification unformatted and unnoticed. A
	// formatter timeout or an invalid runner result is not this refusal: it
	// is infrastructure, and the candidate is captured unformatted as before.
	RefusalFormatFailed = "format-failed"
	// RefusalStore: the durable capture insert refused or failed.
	RefusalStore = "store"
	// RefusalInternal: the capture panicked.
	RefusalInternal = "internal"
)

// CaptureRefusals is the closed list of capture refusal reasons.
var CaptureRefusals = []string{RefusalLifecycle, RefusalExportSize, RefusalBundle, RefusalPreparedInput, RefusalClaimLapsed, RefusalTimeout, RefusalCanceled,
	RefusalProofPhase, RefusalNoChange, RefusalRepairUnchangedTree, RefusalExternalReviewDeclaration, RefusalExternalReviewScope,
	RefusalDeltaBuild, RefusalStore, RefusalInternal, RefusalFormatFailed}

// KnownCaptureRefusal reports whether reason is one of CaptureRefusals.
func KnownCaptureRefusal(reason string) bool { return slices.Contains(CaptureRefusals, reason) }

// AuthorityCaptureRefusal reports the reasons that are authority or
// lifecycle stops rather than a refusal of the exported work: the claim, the
// capture bound, a cancellation, current authority or the lifecycle state
// ended the capture.
func AuthorityCaptureRefusal(reason string) bool {
	switch reason {
	case RefusalLifecycle, RefusalClaimLapsed, RefusalTimeout, RefusalCanceled, RefusalProofPhase:
		return true
	}
	return false
}

// RefusesTheWork reports the reasons that are a verdict against the
// generated work itself: it broke a capture rule that a retry of the same
// work would break again (its size, its external review declaration or
// scope, its delta's bounds, or the formatter refusing it). The flow console shows these as a failed
// execution; every other reason is a safe stop.
func RefusesTheWork(reason string) bool {
	switch reason {
	case RefusalExportSize, RefusalExternalReviewDeclaration, RefusalExternalReviewScope, RefusalDeltaBuild, RefusalFormatFailed:
		return true
	}
	return false
}

// captureStopPrefix prefixes a capture refusal's stop reason.
const captureStopPrefix = "capture-"

// CaptureStopReason is the execution request stop reason of a capture
// refusal: "capture-" and the reason (migration 0059).
func CaptureStopReason(reason string) string { return captureStopPrefix + reason }

// CaptureRefusalOf returns the reason of a capture refusal stop reason, and
// false for any other stop reason.
func CaptureRefusalOf(stopReason string) (string, bool) {
	reason, ok := strings.CutPrefix(stopReason, captureStopPrefix)
	if !ok || !KnownCaptureRefusal(reason) {
		return "", false
	}
	return reason, true
}
