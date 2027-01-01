package podtransport

import (
	"context"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/steptrace"
)

// traceBound bounds the step trace read: the helper reads at most
// steptrace.MaxAuditBytes of the audit log and writes one short line.
const traceBound = 10 * time.Second

// ExportTrace reads the generation's content-free step trace (steptrace)
// through the fixed helper, after the original worker exited. It is
// untrusted evaluation data: a failure only leaves the candidate without a
// trace, and a trace grants nothing. Reviews have no trace.
func (s *Session) ExportTrace(ctx context.Context) (steptrace.Trace, error) {
	if s == nil || s.reviewProfile != nil {
		return steptrace.Trace{}, ErrTransport
	}
	ctx, cancel := context.WithTimeout(ctx, traceBound)
	defer cancel()
	before, err := s.inspect(withReadReserve(ctx, 5*time.Second), true)
	if err != nil || before.workerExitCode == nil {
		return steptrace.Trace{}, ErrTransport
	}
	raw, code, err := s.exchangeFixed(ctx, helperOperation{
		command:     []string{"/workspace-transfer", "trace", "--pod-uid", s.identity.PodUID, "--source-sha", s.sourceSHA},
		outputLimit: 8 + 4*steptrace.MaxSteps, frames: 64, timeout: 5 * time.Second,
	}, nil)
	if err != nil || code != 0 {
		return steptrace.Trace{}, ErrTransport
	}
	return steptrace.Decode(string(raw))
}

// ExportNoChangeTrace reads the no-change form of the generation's step trace
// (steptrace.EncodeNoChange, issue #1331) through the fixed helper, after the
// original worker exited: the same content-free trace as ExportTrace plus
// the count of writes SCC refused by its access policy or phase. It is
// untrusted evaluation data for the operator's no-change diagnostic only: a
// failure only leaves that diagnostic without step counts, and the trace
// grants and decides nothing. Reviews have no trace.
func (s *Session) ExportNoChangeTrace(ctx context.Context) (steptrace.Trace, error) {
	if s == nil || s.reviewProfile != nil {
		return steptrace.Trace{}, ErrTransport
	}
	ctx, cancel := context.WithTimeout(ctx, traceBound)
	defer cancel()
	before, err := s.inspect(withReadReserve(ctx, 5*time.Second), true)
	if err != nil || before.workerExitCode == nil {
		return steptrace.Trace{}, ErrTransport
	}
	raw, code, err := s.exchangeFixed(ctx, helperOperation{
		command:     []string{"/workspace-transfer", "no-change-trace", "--pod-uid", s.identity.PodUID, "--source-sha", s.sourceSHA},
		outputLimit: 8 + 4*steptrace.MaxSteps + 3, frames: 64, timeout: 5 * time.Second,
	}, nil)
	if err != nil || code != 0 {
		return steptrace.Trace{}, ErrTransport
	}
	return steptrace.DecodeNoChange(string(raw))
}

// ExportExplorationTrace reads the exploration form of the generation's step
// trace (steptrace.EncodeExploration, issue #1845) through the fixed helper,
// after the original worker exited: the same content-free trace as
// ExportTrace plus the count of repeated identical reads and whether SCC
// logged its exploration guard stop. It is untrusted
// evaluation data for the operator's exploration diagnostic only: a failure
// (for example a helper of an earlier release, which refuses the operation)
// only leaves that diagnostic without the count, and the trace grants and
// decides nothing. Reviews have no trace.
func (s *Session) ExportExplorationTrace(ctx context.Context) (steptrace.Trace, error) {
	if s == nil || s.reviewProfile != nil {
		return steptrace.Trace{}, ErrTransport
	}
	ctx, cancel := context.WithTimeout(ctx, traceBound)
	defer cancel()
	before, err := s.inspect(withReadReserve(ctx, 5*time.Second), true)
	if err != nil || before.workerExitCode == nil {
		return steptrace.Trace{}, ErrTransport
	}
	raw, code, err := s.exchangeFixed(ctx, helperOperation{
		command:     []string{"/workspace-transfer", "exploration-trace", "--pod-uid", s.identity.PodUID, "--source-sha", s.sourceSHA},
		outputLimit: 8 + 4*steptrace.MaxSteps + 5, frames: 64, timeout: 5 * time.Second,
	}, nil)
	if err != nil || code != 0 {
		return steptrace.Trace{}, ErrTransport
	}
	return steptrace.DecodeExploration(string(raw))
}
