package verificationflow

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/verification"
)

// Issue #1861: a failed renewal or fence names its cause from a closed set,
// and still refuses exactly as before (verification.ErrVerification).
func TestRenewalCausesAreNamed(t *testing.T) {
	for name, c := range map[string]struct {
		err  error
		want string
	}{
		"no-wait limit":            {fenceLimitReached{at: time.Now()}, renewNoWaitStale},
		"claim reserve":            {evidenceWaitLimited{evidenceStale{wait: time.Minute}}, renewClaimBoundStale},
		"own bound":                {evidenceStale{wait: time.Minute}, renewEvidenceStale},
		"issue observation":        {issueObservationStale{}, renewIssueObservationStale},
		"unavailable":              {store.ErrObservationUnavailable, renewEvidenceUnavailable},
		"wrapped unavailable":      {fmt.Errorf("read: %w", store.ErrObservationUnavailable), renewEvidenceUnavailable},
		"refused":                  {verification.ErrVerification, renewProofRefused},
		"anything else is refused": {errors.New("other"), renewProofRefused},
	} {
		if got := proofCause(c.err); got != c.want {
			t.Fatal(name, got)
		}
	}
	if claimCause(store.ErrVerificationClaimLost) != renewClaimLost || claimCause(fmt.Errorf("x: %w", store.ErrVerificationClaimLost)) != renewClaimLost ||
		claimCause(store.ErrExecution) != renewClaimUnavailable || claimCause(context.DeadlineExceeded) != renewClaimUnavailable {
		t.Fatal("claim causes")
	}
	for _, cause := range renewalCauses {
		stop := renewalStop{cause}
		if !errors.Is(stop, verification.ErrVerification) || renewalCause(stop) != cause || renewalStage("runs-renew", stop) != "runs-renew-"+cause {
			t.Fatal("renewal stop", cause)
		}
	}
	if renewalCause(verification.ErrVerification) != "" || renewalStage("runs-renew", errors.New("x")) != "runs-renew" {
		t.Fatal("an error without a cause gained one")
	}
	// An issue observation refusal never waits: no complete scan refreshes it.
	checks := 0
	if _, err := awaitFreshProof(context.Background(), farClaim, func() (verification.Command, error) {
		checks++
		return verification.Command{}, issueObservationStale{}
	}); checks != 1 || !errors.Is(err, verification.ErrVerification) || errors.Is(err, store.ErrObservationUnavailable) {
		t.Fatal("issue observation refusal", checks, err)
	}
	if len(renewalCauses) != 9 {
		t.Fatal("closed set changed without this test", len(renewalCauses))
	}
}

// The diagnostic names a renewal cause only on the steps that carry one, also
// after a failed cleanup, and never an unknown suffix.
func TestDiagnosticNamesTheRenewalCause(t *testing.T) {
	for _, base := range []string{"runs-renew", "baseline-import-renew", "candidate-import-fence", "tests-import-renew"} {
		for _, cause := range renewalCauses {
			stage := base + "-" + cause
			if got := DiagnosticStage(ControllerError{stage}); got != stage {
				t.Fatal("cause not named", stage, got)
			}
			if got := DiagnosticStage(cleanupAfter{cause: ControllerError{"cleanup"}, stage: stage}); got != "cleanup-after-"+stage {
				t.Fatal("cause lost after a failed cleanup", stage, got)
			}
		}
	}
	for _, stage := range []string{"runs-renew-other", "runs-deadline-claim-lost", "reference-import-renew-claim-lost", "config-claim-lost",
		"runs-claim-lost", "candidate-import-transfer-timeout-claim-lost", "claim-lost", "runs-renew-claim-lost-claim-lost"} {
		if got := DiagnosticStage(ControllerError{stage}); got != "unknown" {
			t.Fatal("unbounded stage named", stage, got)
		}
	}
}

// Run 9 (issue #1861): once every run was imported, a renewal's fence waited
// for stale evidence until the claim's reserve; the stop said only
// cleanup-after-runs-renew. The same refusal now names its cause.
func TestClaimBoundStaleRenewalIsNamed(t *testing.T) {
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	// The fake clock (testing/synctest) runs the real 3 s pauses at once.
	synctest.Test(t, func(t *testing.T) {
		checks := 0
		wait := func(limit time.Time, claimUntil func() time.Time, check func() (verification.Command, error)) (string, error) {
			logged.Reset()
			checks = 0
			_, e := fenceWait(context.Background(), limit, claimUntil, check)
			return logged.String(), e
		}
		// The claim ends 25 s from now, so its reserve 10 s from now; the
		// window is far away. Checks at 0, 3, 6 and 9 s; the last leaves
		// less than one pause before the reserve.
		claimEnd := time.Now().Add(evidenceClaimReserve + 10*time.Second)
		window := time.Now().Add(time.Hour)
		line, e := wait(windowBound(time.Time{}, window), func() time.Time { return claimEnd }, staleProofs(time.Hour, -1, nil, &checks))
		stage, err := windowOr(renewalStop{proofCause(e)}, window, "runs-renew")
		if stage != "runs-renew-claim-bound-stale" || DiagnosticStage(cleanupAfter{cause: ControllerError{"cleanup"}, stage: stage}) != "cleanup-after-runs-renew-claim-bound-stale" ||
			!errors.As(err, new(ControllerError)) || checks != 4 {
			t.Fatal("run 9 stop", stage, err, checks)
		}
		if !strings.HasSuffix(line, "verification evidence wait: checks=4 waitedSeconds=9 outcome=claim-bound-stale\n") || strings.Count(line, "\n") != 1 {
			t.Fatalf("wait log %q", line)
		}
		// The wait's own bound (7 s) ended first: evidence-stale.
		line, e = wait(windowBound(time.Time{}, window), farClaim, staleProofs(7*time.Second, -1, nil, &checks))
		if proofCause(e) != renewEvidenceStale || !strings.HasSuffix(line, "checks=3 waitedSeconds=6 outcome=evidence-stale\n") {
			t.Fatal("own bound", e, line)
		}
		// The window (25 s away, its reserve 10 s) ended a wait that
		// paused: verification-window, never no-wait-stale.
		window = time.Now().Add(evidenceClaimReserve + 10*time.Second)
		line, e = wait(windowBound(time.Time{}, window), farClaim, staleProofs(time.Hour, -1, nil, &checks))
		if stage, _ := windowOr(e, window, "runs-renew"); stage != verificationWindowStage || !strings.HasSuffix(line, "checks=4 waitedSeconds=9 outcome=verification-window\n") {
			t.Fatal("window after a wait", stage, e, line)
		}
		// Fresh evidence after a wait is logged as fresh.
		line, e = wait(time.Time{}, farClaim, staleProofs(time.Hour, 2, nil, &checks))
		if e != nil || !strings.HasSuffix(line, "checks=3 waitedSeconds=6 outcome=fresh\n") {
			t.Fatal("fresh after a wait", e, line)
		}
		// A context that ends during the first pause still logs the wait.
		logged.Reset()
		checks = 0
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		_, e = fenceWait(ctx, time.Time{}, farClaim, staleProofs(time.Hour, -1, nil, &checks))
		cancel()
		if line := logged.String(); proofCause(e) != renewEvidenceStale || checks != 1 || !strings.HasSuffix(line, "checks=1 waitedSeconds=1 outcome=evidence-stale\n") {
			t.Fatal("cancelled in the first pause", e, checks, line)
		}
		// A check that did not wait logs nothing: a refusal, or stale
		// evidence at a no-wait limit.
		line, e = wait(time.Time{}, farClaim, staleProofs(time.Hour, 0, verification.ErrVerification, &checks))
		if proofCause(e) != renewProofRefused || line != "" {
			t.Fatal("no wait", e, line)
		}
		line, e = wait(windowBound(time.Now(), time.Now().Add(time.Hour)), farClaim, staleProofs(time.Hour, -1, nil, &checks))
		if proofCause(e) != renewNoWaitStale || line != "" || checks != 1 {
			t.Fatal("no-wait limit", e, line, checks)
		}
	})
}

// runWithMailbox's renewal and fence are closures over a database, so their
// wiring is checked on the source: every failure carries its cause, and the
// renewal before the creates names it too.
func TestRenewalAndFenceCarryTheirCause(t *testing.T) {
	src, err := os.ReadFile("controller.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(src)
	for _, want := range []string{
		"if e != nil {\n\t\t\treturn renewalStop{proofCause(e)}\n\t\t}",
		"if current != c {\n\t\t\treturn renewalStop{renewProofChanged}\n\t\t}",
		"if e := db.CheckVerificationClaim(ctx, claim); e != nil {\n\t\t\treturn renewalStop{claimCause(e)}\n\t\t}",
		"renewed, e := db.RenewVerificationClaim(ctx, claim)\n\t\t\tif e != nil {\n\t\t\t\treturn renewalStop{claimCause(e)}\n\t\t\t}",
		"if renewed := renew(); renewed != nil {\n\t\t\tstage = renewalStage(\"runs-renew\", renewed)",
		"\tstage = renewalStage(stage, e)\n\treturn stage, ControllerError{stage}\n}",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("controller lost %q", want)
		}
	}
}

// currentProof names an issue observation refusal only once every other check
// passed (the snapshot comes with it, as with stale evidence): a changed
// revision, policy or receipt still refuses as such.
func TestCurrentProofNamesTheIssueObservationLast(t *testing.T) {
	src, err := os.ReadFile("proof.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(src)
	from := strings.Index(text, "case errors.Is(err, execution.ErrIssueObservationStale):")
	named := strings.Index(text, "if issueStale {\n\t\treturn verification.Command{}, store.VerificationCandidate{}, intake.Snapshot{}, issueObservationStale{}\n\t}")
	reload := strings.Index(text, "if _, err = verification.Verify(latest, receipt, r.Payload, time.Now()); err != nil {")
	revision := strings.Index(text, "if err != nil || snapshot.Revision != c.IssueRevision || !selected {")
	if from < 0 || !strings.Contains(text[from:from+200], "issueStale, err = true, nil") || named < 0 || reload < 0 || revision < from || named < reload {
		t.Fatal("issue observation refusal wiring", from, named, reload, revision)
	}
}
