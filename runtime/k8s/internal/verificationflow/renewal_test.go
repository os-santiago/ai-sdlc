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
	fastEvidenceRetry(t)
	checks := 0
	// The claim ends inside its reserve after a few checks; the window is
	// far away.
	claimEnd := time.Now().Add(evidenceClaimReserve + 150*time.Millisecond)
	window := time.Now().Add(time.Hour)
	_, e := fenceWait(context.Background(), windowBound(time.Time{}, window), func() time.Time { return claimEnd }, staleProofs(time.Hour, -1, nil, &checks))
	if e == nil || checks < 2 {
		t.Fatal("wait", e, checks)
	}
	stage, err := windowOr(renewalStop{proofCause(e)}, window, "runs-renew")
	if stage != "runs-renew-claim-bound-stale" || DiagnosticStage(cleanupAfter{cause: ControllerError{"cleanup"}, stage: stage}) != "cleanup-after-runs-renew-claim-bound-stale" ||
		!errors.As(err, new(ControllerError)) {
		t.Fatal("run 9 stop", stage, err)
	}
	line := logged.String()
	if !strings.Contains(line, "verification evidence wait: checks=") || !strings.Contains(line, " outcome=claim-bound-stale") || strings.Count(line, "\n") != 1 {
		t.Fatalf("wait log %q", line)
	}
	// The wait's own bound ended first: evidence-stale.
	logged.Reset()
	checks = 0
	_, e = fenceWait(context.Background(), windowBound(time.Time{}, window), farClaim, staleProofs(60*time.Millisecond, -1, nil, &checks))
	if got := proofCause(e); got != renewEvidenceStale || !strings.Contains(logged.String(), " outcome=evidence-stale") {
		t.Fatal("own bound", got, logged.String())
	}
	// Fresh evidence after a wait is logged as fresh; a check that did not
	// wait logs nothing.
	logged.Reset()
	checks = 0
	if _, e = fenceWait(context.Background(), time.Time{}, farClaim, staleProofs(time.Hour, 2, nil, &checks)); e != nil || !strings.Contains(logged.String(), "checks=3 ") || !strings.Contains(logged.String(), " outcome=fresh") {
		t.Fatal("fresh after a wait", e, logged.String())
	}
	logged.Reset()
	checks = 0
	if _, e = fenceWait(context.Background(), time.Time{}, farClaim, staleProofs(time.Hour, 0, verification.ErrVerification, &checks)); proofCause(e) != renewProofRefused || logged.Len() != 0 {
		t.Fatal("no wait", e, logged.String())
	}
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
