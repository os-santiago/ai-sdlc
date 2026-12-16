package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/intake"
)

type fakeResetter struct {
	calls []string
	err   error
	reset intake.BackoffReset
	// recheck is RecheckReadiness's answer.
	recheck intake.ReadinessRecheck
}

func (f *fakeResetter) RecheckReadiness(ctx context.Context, base, actor, note string) (intake.ReadinessRecheck, error) {
	f.calls = append(f.calls, "recheck|"+base+"|"+actor+"|"+note)
	return f.recheck, f.err
}

func (f *fakeResetter) ResetBackoff(ctx context.Context, actor, note string) (intake.BackoffReset, error) {
	f.calls = append(f.calls, actor+"|"+note)
	return f.reset, f.err
}

func TestResetBackoffPrintsTheReplacedBackoff(t *testing.T) {
	before := time.Date(2026, 12, 9, 2, 40, 0, 0, time.UTC)
	f := &fakeResetter{reset: intake.BackoffReset{Repository: "example-org/project", ConfigDigest: strings.Repeat("d", 64), Recorded: true, FailuresBefore: 6,
		NextPollBefore: before, ResetAt: before.Add(-50 * time.Minute)}}
	var out bytes.Buffer
	if err := operate(context.Background(), []string{"reset-backoff", "--actor", "operator", "--note", "egress restored"}, f, &out); err != nil {
		t.Fatal(err)
	}
	var got resetResult
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || got.Version != resetVersion || !got.Recorded || got.FailuresBefore != 6 || !got.NextPollBefore.Equal(before) ||
		got.Repository != "example-org/project" || len(f.calls) != 1 || f.calls[0] != "operator|egress restored" {
		t.Fatal("reset", out.String(), err, f.calls)
	}
	// An idempotent repeat records nothing and prints no reset time.
	f.reset = intake.BackoffReset{Repository: "example-org/project", NextPollBefore: before}
	out.Reset()
	if err := operate(context.Background(), []string{"reset-backoff", "--actor", "operator", "--note", "again"}, f, &out); err != nil ||
		!strings.Contains(out.String(), `"recorded": false`) || strings.Contains(out.String(), "resetAt") {
		t.Fatal("repeat", out.String(), err)
	}
}

func TestResetBackoffRefusesIncompleteArgumentsAndNamesRefusals(t *testing.T) {
	for _, args := range [][]string{
		nil, {"reset"}, {"reset-backoff"}, {"reset-backoff", "--actor", "operator"}, {"reset-backoff", "--note", "why"},
		{"reset-backoff", "--actor", "operator", "--note", "why", "extra"}, {"reset-backoff", "--actor", "operator", "--note", "why", "--repository", "x/y"},
	} {
		f := &fakeResetter{}
		if err := operate(context.Background(), args, f, &bytes.Buffer{}); !errors.Is(err, errUsage) || len(f.calls) != 0 {
			t.Fatal("usage", args, err)
		}
	}
	for _, tc := range []struct {
		err  error
		want string
	}{
		{intake.ErrNoCursor, "no cursor"},
		{intake.ErrScanInProgress, "scan holds"},
		{intake.ErrResetRefused, "refused"},
		{errors.New("pq: password authentication failed for user secret"), "refused"},
	} {
		err := operate(context.Background(), []string{"reset-backoff", "--actor", "operator", "--note", "why"}, &fakeResetter{err: tc.err}, &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "secret") {
			t.Fatal("refusal", tc.err, err)
		}
	}
}

// The incomplete-scan line keeps its bounded step and adds the persisted
// backoff the doctor reads.
func TestScanIncompleteLineNamesStepAndBackoff(t *testing.T) {
	if got := scanIncompleteLine(errors.New("GitHub transport unavailable https://api.github.com/repos/x?token=y")); got != "intake scan incomplete at other; cursor retained" {
		t.Fatal(got)
	}
}
