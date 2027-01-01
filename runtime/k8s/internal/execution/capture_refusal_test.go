package execution

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repair"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// Each capture refusal reason has one bounded diagnostic stage (#984): an
// unchanged repair tree is repair-no-change, every other reason
// capture-<reason>, and anything unnamed the generic capture stage. The
// stage survives a cleanup failure, and only the closed list is logged.
func TestCaptureRefusalStagesAreBounded(t *testing.T) {
	for _, reason := range candidate.CaptureRefusals {
		want := "capture-" + reason
		if reason == candidate.RefusalRepairUnchangedTree {
			want = repair.NoChangeStage
		}
		failure := captureFailure{reason: reason, trace: "n3.r1.l0.s0.q0.e2t-.b0.h0.o0.x1"}
		for _, err := range []error{failure, cleanupFailure{cause: failure, step: "cleanup-pod"}} {
			if got := DiagnosticStage(err); got != want {
				t.Fatalf("%s: stage %q, want %q", reason, got, want)
			}
			if GenerationTraceDiagnostic(err) != failure.trace {
				t.Fatal("refused capture lost its trace", reason)
			}
		}
		if failure.Error() != "execution controller stopped: "+want {
			t.Fatal("error text", failure.Error())
		}
	}
	for _, tc := range []struct {
		err  error
		want string
	}{
		{captureFailure{}, "capture"},
		{captureFailure{reason: "private path"}, "capture"},
		{ControllerError{"capture-private path"}, "unknown"},
		{ControllerError{"capture-unknown-reason"}, "unknown"},
		// The unchanged tree is only ever logged as repair-no-change.
		{ControllerError{"capture-repair-unchanged-tree"}, "unknown"},
	} {
		if got := DiagnosticStage(tc.err); got != tc.want {
			t.Fatalf("%v: stage %q, want %q", tc.err, got, tc.want)
		}
	}
	if GenerationTraceDiagnostic(captureFailure{reason: candidate.RefusalStore}) != "" {
		t.Fatal("a refusal without a read trace carries one")
	}
}

// Authority and lifecycle refusals stay distinct from refusals of the
// exported work: only the former are ErrAuthority.
func TestCaptureRefusalKeepsAuthorityDistinct(t *testing.T) {
	for _, reason := range candidate.CaptureRefusals {
		err := error(CaptureRefusal{reason})
		authority := candidate.AuthorityCaptureRefusal(reason)
		if errors.Is(err, ErrAuthority) != authority || errors.Is(err, ErrCaptureRefused) == authority {
			t.Fatal("refusal class", reason)
		}
		if CaptureRefusalReason(err) != reason || err.Error() != "candidate capture refused: "+reason {
			t.Fatal("refusal reason", reason)
		}
	}
	if CaptureRefusalReason(CaptureRefusal{"private path"}) != "" || CaptureRefusalReason(ErrAuthority) != "" {
		t.Fatal("an unnamed refusal was named")
	}
}

// storedStop reads the execution request's stop reason.
func storedStop(t *testing.T, f *lifecycleFixture, l *Lifecycle) string {
	t.Helper()
	var reason string
	if err := f.Admin.Pool.QueryRow(`SELECT stop_reason FROM execution_requests WHERE id=$1`, l.durable.Claim.ID).Scan(&reason); err != nil {
		t.Fatal(err)
	}
	return reason
}

// A refused capture stops the request with its named reason, and its stop
// carries the generation's trace counts for the log line, as a step-budget
// run without a change does; nothing is persisted.
func TestRefusedCaptureNamesItsReasonAndCarriesTheTrace(t *testing.T) {
	for _, c := range []struct {
		name   string
		budget bool
		export func(*testing.T, *Lifecycle, []byte) []byte
		reason string
	}{
		// A clean exit that left the source tree unchanged.
		{"no-change", false, func(_ *testing.T, l *Lifecycle, _ []byte) []byte { return l.prepared.Source() }, candidate.RefusalNoChange},
		// An export bound to another source cannot form a delta.
		{"delta-build", false, func(t *testing.T, _ *Lifecycle, raw []byte) []byte {
			b, err := workspacebundle.Decode(raw)
			if err != nil {
				t.Fatal(err)
			}
			b.SourceSHA = strings.Repeat("e", 40)
			if raw, err = workspacebundle.Encode(b); err != nil {
				t.Fatal(err)
			}
			return raw
		}, candidate.RefusalDeltaBuild},
		// A step-budget export that does not decode is not "unchanged": it
		// reaches the capture, which names it.
		{"step-budget bundle", true, func(*testing.T, *Lifecycle, []byte) []byte { return []byte(`{"version":"x"}`) }, candidate.RefusalBundle},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, l, _, raw, pod := exitedWorkerFixture(t)
			candidatePrivileges(t, f.preparationFixture.fixture)
			end := &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), raw: c.export(t, l, raw), trace: fixtureTrace()}
			var driven error
			if c.budget {
				end.code, driven = candidate.StepBudgetExitCode, nonzeroWorkerExit{candidate.StepBudgetExitCode}
			}
			stage := "execution"
			record, err := finishGeneration(context.Background(), f.db, l, end, driven, &stage)
			if err == nil || record.RequestID != "" {
				t.Fatal("refused capture returned a candidate")
			}
			want := "capture-" + c.reason
			if DiagnosticStage(err) != want || stage != want {
				t.Fatal("stage", DiagnosticStage(err), stage)
			}
			if trace := GenerationTraceDiagnostic(err); trace != "n3.r1.l0.s0.q0.e2t-.b0.h0.o0.x1" {
				t.Fatal("stop trace", trace)
			}
			if got := storedStop(t, f, l); got != candidate.CaptureStopReason(c.reason) {
				t.Fatal("stored stop reason", got)
			}
			if f.Count(t, `SELECT count(*) FROM execution_candidates`) != 0 {
				t.Fatal("refused capture persisted")
			}
		})
	}
}

// An unnamed refusal stops the request as uncertain, exactly as before; the
// same fallback applies when the schema refuses a named reason (no 0059).
func TestUnnamedCaptureRefusalStopsUncertain(t *testing.T) {
	f, l, _, _ := candidateFixture(t)
	stopRefusedCapture(f.db, l.durable.Claim, "")
	if got := storedStop(t, f, l); got != "uncertain" {
		t.Fatal("stored stop reason", got)
	}
	// A stopped claim is never restopped with another reason.
	stopRefusedCapture(f.db, l.durable.Claim, candidate.RefusalStore)
	if got := storedStop(t, f, l); got != "uncertain" {
		t.Fatal("restopped", got)
	}
}

// The store admits a named capture stop reason, never an arbitrary one.
func TestStopExecutionClaimAdmitsOnlyNamedCaptureReasons(t *testing.T) {
	f, l, _, _ := candidateFixture(t)
	for _, reason := range []string{"capture-private path", "capture-", "capture-unknown", "candidate-captured"} {
		if f.db.StopExecutionClaim(context.Background(), l.durable.Claim, reason) == nil {
			t.Fatal("arbitrary stop reason accepted", reason)
		}
	}
	if err := f.db.StopExecutionClaim(context.Background(), l.durable.Claim, candidate.CaptureStopReason(candidate.RefusalExternalReviewScope)); err != nil {
		t.Fatal(err)
	}
	if got := storedStop(t, f, l); got != "capture-external-review-scope" {
		t.Fatal("stored stop reason", got)
	}
}

// The capture's own preconditions are named too: an empty export
// (export-size), a claim that ended before the capture (claim-lapsed), and a
// lifecycle that already stopped (lifecycle, which never restops the claim).
func TestCapturePreconditionRefusalsAreNamed(t *testing.T) {
	t.Run("export-size", func(t *testing.T) {
		f, l, _, _ := candidateFixture(t)
		if _, err := l.CaptureCandidate(context.Background(), nil); CaptureRefusalReason(err) != candidate.RefusalExportSize || !errors.Is(err, ErrCaptureRefused) {
			t.Fatal("empty export", err)
		}
		if got := storedStop(t, f, l); got != "capture-export-size" {
			t.Fatal("stored stop reason", got)
		}
		// The lifecycle stopped: a second capture is a lifecycle refusal,
		// an authority stop, and leaves the stored reason alone.
		_, err := l.CaptureCandidate(context.Background(), []byte("x"))
		if CaptureRefusalReason(err) != candidate.RefusalLifecycle || !errors.Is(err, ErrAuthority) {
			t.Fatal("stopped lifecycle", err)
		}
		if got := storedStop(t, f, l); got != "capture-export-size" {
			t.Fatal("lifecycle refusal restopped", got)
		}
	})
	t.Run("claim-lapsed", func(t *testing.T) {
		f, l, _, raw := candidateFixture(t)
		f.shortenLifecycle(t, l)
		time.Sleep(time.Until(l.durable.Claim.Until) + 30*time.Millisecond)
		_, err := l.CaptureCandidate(context.Background(), raw)
		if CaptureRefusalReason(err) != candidate.RefusalClaimLapsed || !errors.Is(err, ErrAuthority) {
			t.Fatal("lapsed claim", err)
		}
		if f.Count(t, `SELECT count(*) FROM execution_candidates`) != 0 {
			t.Fatal("lapsed capture persisted")
		}
	})
}

// A context that ended is named by how it ended: a passed claim is
// claim-lapsed, a passed deadline within the claim is timeout, and a
// cancellation is canceled, never a timeout.
func TestCaptureLapseTellsCancellationFromDeadline(t *testing.T) {
	l := &Lifecycle{}
	l.durable.Claim.Until = time.Now().Add(time.Minute)
	if got := l.lapse(context.Background()); got != "" {
		t.Fatal("live context lapsed", got)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if got := l.lapse(canceled); got != candidate.RefusalCanceled {
		t.Fatal("cancellation", got)
	}
	expired, stop := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer stop()
	if got := l.lapse(expired); got != candidate.RefusalTimeout {
		t.Fatal("deadline", got)
	}
	if got := l.authorityRefusal(context.Background()); got != candidate.RefusalProofPhase {
		t.Fatal("refused proof", got)
	}
	l.durable.Claim.Until = time.Now().Add(-time.Second)
	if got := l.lapse(canceled); got != candidate.RefusalClaimLapsed {
		t.Fatal("lapsed claim", got)
	}
}

// An assignment whose expiry or round deadline passed is the attempt's time
// running out (claim-lapsed), never a bad prepared input.
func TestExpiredAssignmentIsALapseNotAPreparedInput(t *testing.T) {
	now := time.Now()
	ms := func(d time.Duration) int64 { return now.Add(d).UnixMilli() }
	for name, c := range map[string]struct {
		raw    string
		lapsed bool
	}{
		"live":           {fmt.Sprintf(`{"expiresAt":%d}`, ms(time.Minute)), false},
		"expired":        {fmt.Sprintf(`{"expiresAt":%d}`, ms(-time.Second)), true},
		"at expiry":      {fmt.Sprintf(`{"expiresAt":%d}`, now.UnixMilli()), true},
		"round deadline": {fmt.Sprintf(`{"expiresAt":%d,"externalReview":{"lineage":{"deadlineAt":%d}}}`, ms(time.Minute), ms(-time.Second)), true},
		"live round":     {fmt.Sprintf(`{"expiresAt":%d,"externalReview":{"lineage":{"deadlineAt":%d}}}`, ms(time.Minute), ms(time.Minute)), false},
		"undecodable":    {`{`, false},
		"no expiry":      {`{}`, false},
	} {
		if assignmentLapsed([]byte(c.raw), now) != c.lapsed {
			t.Fatal(name)
		}
	}
}

// A panic inside the capture is named internal and stops the request so.
func TestCapturePanicIsInternal(t *testing.T) {
	f, l, _, raw := candidateFixture(t)
	// A model policy loader that panics in the first proof phase.
	l.model.load = func(context.Context) (ModelPolicy, error) { panic("fixture") }
	record, err := l.CaptureCandidate(context.Background(), raw)
	if CaptureRefusalReason(err) != candidate.RefusalInternal || record.RequestID != "" {
		t.Fatal("panic", err)
	}
	if got := storedStop(t, f, l); got != "capture-internal" {
		t.Fatal("stored stop reason", got)
	}
	if f.Count(t, `SELECT count(*) FROM execution_candidates`) != 0 {
		t.Fatal("panicked capture persisted")
	}
}
