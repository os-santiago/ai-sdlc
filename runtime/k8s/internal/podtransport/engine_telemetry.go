package podtransport

import (
	"context"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/enginetelemetry"
)

// engineTelemetryBound bounds the engine self-report read: the helper reads
// and validates at most enginetelemetry.MaxRecordBytes and writes it back.
const engineTelemetryBound = 10 * time.Second

// ExportEngineTelemetry reads the generation's engine self-report record
// (enginetelemetry, issue #1670) through the fixed helper, after the original
// worker exited, and validates it again here: the helper runs in the pod.
// It is untrusted evaluation data: a failure only leaves the attempt's
// self-report unrecorded, and nothing grants or decides on it. Reviews have
// no record.
func (s *Session) ExportEngineTelemetry(ctx context.Context) (enginetelemetry.Record, error) {
	if s == nil || s.reviewProfile != nil {
		return enginetelemetry.Record{}, ErrTransport
	}
	ctx, cancel := context.WithTimeout(ctx, engineTelemetryBound)
	defer cancel()
	before, err := s.inspect(withReadReserve(ctx, 5*time.Second), true)
	if err != nil || before.workerExitCode == nil {
		return enginetelemetry.Record{}, ErrTransport
	}
	raw, code, err := s.exchangeFixed(ctx, helperOperation{
		command:     []string{"/workspace-transfer", "engine-telemetry", "--pod-uid", s.identity.PodUID, "--source-sha", s.sourceSHA},
		outputLimit: enginetelemetry.MaxRecordBytes, frames: 1024, timeout: 5 * time.Second,
	}, nil)
	if err != nil || code != 0 {
		return enginetelemetry.Record{}, ErrTransport
	}
	record, err := enginetelemetry.DecodeRecord(raw)
	if err != nil {
		return enginetelemetry.Record{}, ErrTransport
	}
	return record, nil
}
