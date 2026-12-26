package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/intake"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

const readinessBase = "0123456789abcdef0123456789abcdef01234567"

// A readiness hold is logged once, when it begins, with its fixed cause and
// base revision; fail-open warnings and an unavailable gate are logged on
// every scan that records them.
func TestHoldLinesNameReadinessHoldsAndWarnings(t *testing.T) {
	lines := holdLines(intake.ScanResult{
		Holds: []intake.Hold{{Issue: 70, Reason: store.LaneHoldNotReady, Cause: store.CauseBaselineRed, Base: readinessBase, Fresh: true},
			{Issue: 71, Reason: store.LaneHoldNotReady, Cause: store.HoldCauseChecking, Base: readinessBase}},
		ReadinessWarnings:    []intake.ReadinessWarning{{Issue: 72, Base: readinessBase, Warning: "readiness-error"}},
		ReadinessUnavailable: 2,
		ReadinessInherited:   []intake.ReadinessInherited{{Issue: 73, Base: readinessBase, Inherited: strings.Repeat("f", 40)}},
	})
	want := []string{
		"intake held issue #70: repository-not-ready cause=baseline-red (base revision " + readinessBase + ")",
		"warning: intake recorded issue #72 without a ready repository: readiness-error (base revision " + readinessBase + ")",
		"intake recorded issue #73: readiness-inherited from base revision " + strings.Repeat("f", 40) + " (base revision " + readinessBase + " is still checked)",
		"warning: intake repository readiness gate unavailable; recorded 2 issue transitions without it",
	}
	if !slices.Equal(lines, want) {
		t.Fatalf("lines %q", lines)
	}
}

func TestRepositoryReadinessIsOnByDefault(t *testing.T) {
	t.Setenv("AI_SDLC_INTAKE_REPOSITORY_READINESS", "")
	if !repositoryReadiness() {
		t.Fatal("the readiness gate is on by default")
	}
	t.Setenv("AI_SDLC_INTAKE_REPOSITORY_READINESS", "off")
	if repositoryReadiness() {
		t.Fatal("the opt-out was ignored")
	}
}

func TestHeadReadinessLine(t *testing.T) {
	if line := headReadinessLine(store.Readiness{}, intake.ErrReadinessNotApplicable); line != "" {
		t.Fatal(line)
	}
	if line := headReadinessLine(store.Readiness{}, errors.New("pq: password authentication failed for user secret")); strings.Contains(line, "secret") || !strings.HasPrefix(line, "warning:") {
		t.Fatal(line)
	}
	line := headReadinessLine(store.Readiness{BaseRevision: readinessBase, State: store.ReadinessNotReady, Cause: store.CauseCacheIncomplete}, nil)
	if line != "intake repository readiness of base revision "+readinessBase+": not-ready cause=cache-incomplete" {
		t.Fatal(line)
	}
	// An error that kept an earlier not-ready cause names it.
	line = headReadinessLine(store.Readiness{BaseRevision: readinessBase, State: store.ReadinessError, Cause: store.CauseInfrastructure, EffectiveResult: store.CauseBaselineRed}, nil)
	if line != "intake repository readiness of base revision "+readinessBase+": error cause=infrastructure effective=baseline-red" {
		t.Fatal(line)
	}
}

// recheck-readiness prints the re-checked record and forwards the actor,
// note and optional revision; it refuses incomplete arguments and names
// refusals without driver text.
func TestRecheckReadiness(t *testing.T) {
	f := &fakeResetter{recheck: intake.ReadinessRecheck{Repository: "example-org/project", BaseRevision: readinessBase, Before: store.ReadinessNotReady}}
	var out bytes.Buffer
	if err := operate(context.Background(), []string{"recheck-readiness", "--actor", "operator", "--note", "cache refilled"}, f, &out); err != nil {
		t.Fatal(err)
	}
	var got recheckResult
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || got.Version != recheckVersion || got.BaseRevision != readinessBase || got.Before != store.ReadinessNotReady ||
		!got.Requested || len(f.calls) != 1 || f.calls[0] != "recheck||operator|cache refilled" {
		t.Fatal(out.String(), err, f.calls)
	}
	f.calls, f.recheck.Before = nil, store.ReadinessRunning
	out.Reset()
	if err := operate(context.Background(), []string{"recheck-readiness", "--actor", "operator", "--note", "why", "--revision", readinessBase}, f, &out); err != nil ||
		!strings.Contains(out.String(), `"requested": false`) || f.calls[0] != "recheck|"+readinessBase+"|operator|why" {
		t.Fatal(out.String(), err, f.calls)
	}
	for _, args := range [][]string{{"recheck-readiness"}, {"recheck-readiness", "--actor", "operator"}, {"recheck-readiness", "--note", "why"},
		{"recheck-readiness", "--actor", "operator", "--note", "why", "extra"}} {
		f := &fakeResetter{}
		if err := operate(context.Background(), args, f, &bytes.Buffer{}); !errors.Is(err, errRecheckUsage) || len(f.calls) != 0 {
			t.Fatal("usage", args, err)
		}
	}
	for _, tc := range []struct {
		err  error
		want string
	}{{intake.ErrNoReadiness, "no readiness record"}, {errors.New("pq: secret"), "refused"}} {
		err := operate(context.Background(), []string{"recheck-readiness", "--actor", "operator", "--note", "why"}, &fakeResetter{err: tc.err}, &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "secret") {
			t.Fatal(tc.err, err)
		}
	}
}

// Disposition holds, releases and settles are logged by issue number and a
// fixed reason only, never issue content.
func TestHoldLinesNameDispositions(t *testing.T) {
	lines := holdLines(intake.ScanResult{
		Holds: []intake.Hold{{Issue: 80, Reason: store.LaneHoldDispositionPending, Base: readinessBase, Fresh: true},
			{Issue: 81, Reason: store.LaneHoldNotAffected, Base: readinessBase}},
		Dispositions:           []intake.DispositionRelease{{Issue: 82, Reason: store.DispositionNotAffected}, {Issue: 83, Reason: store.ReleaseDispositionExpired}},
		DispositionUnavailable: 1,
		DispositionsSuperseded: 2,
	})
	want := []string{
		"intake held issue #80: dependency-pending (base revision " + readinessBase + ")",
		"intake ended issue #82 at intake: dependency disposition not affected; no execution request is created",
		"intake released issue #83 to generation: dependency disposition disposition-expired",
		"warning: intake dependency disposition gate unavailable; recorded 1 issue transitions without it",
		"intake superseded 2 open dependency dispositions whose issue is no longer eligible",
	}
	if !slices.Equal(lines, want) {
		t.Fatalf("%q", lines)
	}
}
