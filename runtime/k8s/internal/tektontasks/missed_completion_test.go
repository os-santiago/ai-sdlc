package tektontasks

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// passingSummary is a maven-build-test summary of a green build.
const passingSummary = `{"module":"rest-villains","mavenExitCode":0,"reports":33,"tests":200,"failures":0,"errors":0,"skipped":0,"failingTests":[],"compilerErrors":[],"missingDependencies":false,"truncated":false}`

// gapCluster reproduces the D1 first-run condition (#1703): the run is
// observed running once, then every read fails (or, with stall, blocks until
// its context ends) until the gap closes, while the PipelineRun has already
// finished; reads after the gap see the finished run. A read bounded by a
// deadline at or before the gap's end (the wait loop's own reads, when the
// gap ends at the run's deadline) never sees it: only a read made with a
// fresh bound after the deadline (the final read) can.
type gapCluster struct {
	*fakeCluster
	gapEnds  time.Time
	failure  error
	stall    bool
	reads    int
	finished map[string]any
}

func (g *gapCluster) Get(ctx context.Context, _ string) (map[string]any, error) {
	g.reads++
	// A read whose context has ended fails at once, as the dynamic client's
	// does: only a read on a live context can see the finished run.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if g.reads == 1 {
		return status("Unknown", ""), nil
	}
	if deadline, bounded := ctx.Deadline(); time.Now().Before(g.gapEnds) || (bounded && !deadline.After(g.gapEnds)) {
		if g.stall {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return nil, g.failure
	}
	return g.finished, nil
}

func unauthorized() error {
	return apierrors.NewUnauthorized("Unauthorized")
}

// A run that finished while every read failed until the deadline is
// answered with its result after one last bounded read, not as a timeout
// and not cancelled (#1703: a passing build reported as a 600 s timeout).
func TestToolRunFinishedDuringFailedReadsIsNotATimeout(t *testing.T) {
	call := ToolCall{Tool: "build_test", Target: "rest-villains"}
	window := 80 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), window)
	defer cancel()
	deadline, _ := ctx.Deadline()
	cluster := &gapCluster{fakeCluster: &fakeCluster{}, gapEnds: deadline, failure: unauthorized(), finished: summaryStatus(passingSummary)}
	journal := &memJournal{}
	started := time.Now()
	result, err := InvokeTool(ctx, cluster, journal, &ToolBudget{MaxCalls: 1, MaxSeconds: 600}, manifest(), call, sha, "", time.Millisecond)
	if err != nil || !result.Passed || result.PipelineRun != "run-1" {
		t.Fatal("finished run lost", result, err)
	}
	// Answered within a bounded delay after the deadline: the final read's
	// bound, never the cleanup or the next window.
	if elapsed := time.Since(started); elapsed > window+FinalObserveTimeout {
		t.Fatal("answer delayed", elapsed)
	}
	if cluster.cancelled != "" || journal.finished[1].State != "passed" || cluster.reads < 3 {
		t.Fatal("finished run cancelled or misjournaled", cluster.cancelled, journal.finished, cluster.reads)
	}
}

// A completion inside the window, after a stretch of failed reads, is
// answered at the next poll: the loop keeps reading through failures.
func TestToolRunFinishedMidWindowAnswersAtTheNextPoll(t *testing.T) {
	call := ToolCall{Tool: "build_test", Target: "rest-villains"}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cluster := &gapCluster{fakeCluster: &fakeCluster{}, gapEnds: time.Now().Add(30 * time.Millisecond), failure: unauthorized(), finished: summaryStatus(passingSummary)}
	started := time.Now()
	result, err := InvokeTool(ctx, cluster, &memJournal{}, &ToolBudget{MaxCalls: 1, MaxSeconds: 600}, manifest(), call, sha, "", time.Millisecond)
	if err != nil || !result.Passed || cluster.cancelled != "" {
		t.Fatal("mid-window completion", result, err, cluster.cancelled)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatal("mid-window completion answered late", elapsed)
	}
}

// One stalled read is bounded by its own timeout, so it cannot consume the
// rest of the window: the next read sees the finished run long before the
// deadline (never-hang).
func TestStalledReadDoesNotConsumeTheToolWindow(t *testing.T) {
	previous := observeTimeout
	observeTimeout = 20 * time.Millisecond
	t.Cleanup(func() { observeTimeout = previous })
	call := ToolCall{Tool: "build_test", Target: "rest-villains"}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cluster := &gapCluster{fakeCluster: &fakeCluster{}, gapEnds: time.Now().Add(30 * time.Millisecond), stall: true, finished: summaryStatus(passingSummary)}
	started := time.Now()
	result, err := InvokeTool(ctx, cluster, &memJournal{}, &ToolBudget{MaxCalls: 1, MaxSeconds: 600}, manifest(), call, sha, "", time.Millisecond)
	if err != nil || !result.Passed || cluster.cancelled != "" {
		t.Fatal("stalled read", result, err, cluster.cancelled)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatal("stalled read held the window", elapsed)
	}
}

// A run still going at the deadline stays a timeout and is cancelled, even
// after the final read, and the timeout names what the loop observed with
// fixed classes only.
func TestToolTimeoutCarriesTheWaitObservations(t *testing.T) {
	call := ToolCall{Tool: "build_test", Target: "rest-villains"}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	cluster := &gapCluster{fakeCluster: &fakeCluster{}, gapEnds: time.Now().Add(time.Hour), failure: unauthorized()}
	_, err := InvokeTool(ctx, cluster, &memJournal{}, &ToolBudget{MaxCalls: 1, MaxSeconds: 600}, manifest(), call, sha, "", time.Millisecond)
	var timeout *ToolTimeoutError
	if !errors.As(err, &timeout) || cluster.cancelled != "run-1" {
		t.Fatal("timeout", err, cluster.cancelled)
	}
	seen := timeout.Observations
	if seen.Reads != cluster.reads || seen.ReadFailures != cluster.reads-1 || seen.LastFailure != "unauthorized" || seen.LastCondition != "Unknown" {
		t.Fatal("observations", seen, cluster.reads)
	}
	// A run still running at the final read is a timeout too.
	running := &fakeCluster{reads: []map[string]any{status("Unknown", "")}}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel2()
	if _, err := InvokeTool(ctx2, running, &memJournal{}, &ToolBudget{MaxCalls: 1, MaxSeconds: 600}, manifest(), call, sha, "", time.Millisecond); !errors.As(err, &timeout) ||
		timeout.Observations.ReadFailures != 0 || timeout.Observations.LastCondition != "Unknown" || timeout.Observations.LastFailure != "" {
		t.Fatal("running at the deadline", err)
	}
}

// Read failures are named by fixed classes, never their text.
func TestReadFailureClasses(t *testing.T) {
	gr := schema.GroupResource{Group: "tekton.dev", Resource: "pipelineruns"}
	for err, want := range map[error]string{
		unauthorized():                       "unauthorized",
		apierrors.NewForbidden(gr, "r", nil): "forbidden",
		apierrors.NewNotFound(gr, "r"):       "not-found",
		apierrors.NewTooManyRequests("x", 1): "throttled",
		context.DeadlineExceeded:             "timeout",
		apierrors.NewServiceUnavailable("x"): "unavailable",
		errors.New("secret detail"):          "other",
	} {
		if got := readFailureClass(err); got != want {
			t.Fatal(err, got, want)
		}
	}
	if conditionStatus(map[string]any{}) != "none" || conditionStatus(status("Weird", "")) != "other" || conditionStatus(status("False", "")) != "False" {
		t.Fatal("condition status")
	}
}

// stoppingCluster cancels the caller on its third read, as a lost authority
// does, and from then on reads the run finished for any live context.
type stoppingCluster struct {
	*fakeCluster
	stop  context.CancelFunc
	reads int
}

func (s *stoppingCluster) Get(ctx context.Context, _ string) (map[string]any, error) {
	s.reads++
	switch {
	case s.reads < 3:
		return status("Unknown", ""), nil
	case s.reads == 3:
		s.stop()
		return nil, unauthorized()
	case ctx.Err() != nil:
		return nil, ctx.Err()
	}
	return summaryStatus(passingSummary), nil
}

// The final read is only for a deadline: a run cancelled for another reason
// (authority lost, the controller stopping) stays an error and is cancelled,
// even when the run finished meanwhile.
func TestToolRunCancelledForAnotherReasonSkipsTheFinalRead(t *testing.T) {
	call := ToolCall{Tool: "build_test", Target: "rest-villains"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cluster := &stoppingCluster{fakeCluster: &fakeCluster{}, stop: cancel}
	journal := &memJournal{}
	_, err := InvokeTool(ctx, cluster, journal, &ToolBudget{MaxCalls: 1, MaxSeconds: 600}, manifest(), call, sha, "", time.Millisecond)
	var timeout *ToolTimeoutError
	if !errors.Is(err, ErrDeadline) || errors.As(err, &timeout) || cluster.cancelled != "run-1" || journal.finished[1].State != "error" {
		t.Fatal("cancellation", err, cluster.cancelled, journal.finished)
	}
}

// The final read's outcome is validated like any other: a finished run that
// reports another commit is refused, never accepted as the run's outcome.
func TestFinalReadOutcomeIsValidated(t *testing.T) {
	request, err := FromTool(manifest(), "build_test", "rest-villains", nil, sha)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	deadline, _ := ctx.Deadline()
	other := summaryStatus(passingSummary)
	other["status"].(map[string]any)["results"].([]any)[0].(map[string]any)["value"] = strings.Repeat("0", 40)
	cluster := &gapCluster{fakeCluster: &fakeCluster{}, gapEnds: deadline, failure: unauthorized(), finished: other}
	outcome, err := Run(ctx, cluster, request, "", time.Millisecond)
	if !errors.Is(err, ErrOutcome) || errors.Is(err, ErrDeadline) || outcome.Succeeded || cluster.reads < 3 {
		t.Fatal("unvalidated final read", outcome, err, cluster.reads)
	}
}
