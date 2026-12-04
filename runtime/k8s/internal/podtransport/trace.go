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
