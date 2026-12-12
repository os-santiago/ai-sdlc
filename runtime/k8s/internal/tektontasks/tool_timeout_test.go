package tektontasks

import (
	"context"
	"errors"
	"testing"
	"time"
)

// refusingJournal refuses the timeout state, as a schema before migration
// 0070 does.
type refusingJournal struct{ memJournal }

func (j *refusingJournal) Finish(ctx context.Context, sequence int, record ToolRecord) error {
	if record.State == "timeout" {
		return errors.New("tool call journal transition refused")
	}
	return j.memJournal.Finish(ctx, sequence, record)
}

// A run still going when the deadline passes is cancelled, journaled as a
// timeout with its PipelineRun, and reported as a ToolTimeoutError (an
// ErrDeadline) naming that run (#1194).
func TestToolRunCancelledAtTheDeadlineIsATimeout(t *testing.T) {
	call := ToolCall{Tool: "build_test", Target: "rest-villains"}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	cluster := &fakeCluster{reads: []map[string]any{status("Unknown", "")}}
	journal := &memJournal{}
	_, err := InvokeTool(ctx, cluster, journal, &ToolBudget{MaxCalls: 1, MaxSeconds: 600}, manifest(), call, sha, "", time.Millisecond)
	var timeout *ToolTimeoutError
	if !errors.As(err, &timeout) || !errors.Is(err, ErrDeadline) || timeout.PipelineRun != "run-1" || cluster.cancelled != "run-1" ||
		timeout.Unconfirmed || timeout.Deadline <= 0 || timeout.Deadline > 30*time.Millisecond || timeout.Elapsed < timeout.Deadline {
		t.Fatal("timeout", err, cluster.cancelled)
	}
	if record := journal.finished[1]; record.State != "timeout" || record.PipelineRun != "run-1" || record.Revision != sha || record.SummarySHA256 != "" {
		t.Fatal("journal", record)
	}
	// The deadline is the caller's when it is earlier than the reservation;
	// a failed cancellation is reported as unconfirmed, still a timeout.
	ctx3, cancel3 := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel3()
	failing := &fakeCluster{reads: []map[string]any{status("Unknown", "")}, cancelErr: errors.New("forbidden")}
	journal3 := &memJournal{}
	_, err = InvokeTool(ctx3, failing, journal3, &ToolBudget{MaxCalls: 1, MaxSeconds: 600}, manifest(), call, sha, "", time.Millisecond)
	if !errors.As(err, &timeout) || !timeout.Unconfirmed || journal3.finished[1].State != "timeout" {
		t.Fatal("unconfirmed cancellation", err, journal3.finished)
	}
	// A schema without the timeout state still journals the run as an error.
	old := &refusingJournal{}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel2()
	_, err = InvokeTool(ctx2, &fakeCluster{reads: []map[string]any{status("Unknown", "")}}, old, &ToolBudget{MaxCalls: 1, MaxSeconds: 600}, manifest(), call, sha, "", time.Millisecond)
	if !errors.As(err, &timeout) || old.finished[1].State != "error" || old.finished[1].PipelineRun != "run-1" {
		t.Fatal("pre-0070 fallback", err, old.finished)
	}
}

// A run cancelled for another reason (the caller stopped it, for example
// because authority was lost) stays an error, not a timeout.
func TestToolRunCancelledWithoutTheDeadlineStaysAnError(t *testing.T) {
	call := ToolCall{Tool: "build_test", Target: "rest-villains"}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancel)
	journal := &memJournal{}
	_, err := InvokeTool(ctx, &fakeCluster{reads: []map[string]any{status("Unknown", "")}}, journal, &ToolBudget{MaxCalls: 1, MaxSeconds: 600}, manifest(), call, sha, "", time.Millisecond)
	var timeout *ToolTimeoutError
	if !errors.Is(err, ErrDeadline) || errors.As(err, &timeout) || journal.finished[1].State != "error" {
		t.Fatal("cancellation", err, journal.finished)
	}
}
