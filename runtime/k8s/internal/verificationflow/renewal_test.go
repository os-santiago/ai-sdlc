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

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/execution"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/intake"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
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

// Run 9 (issue #1861): once every run was imported, a renewal failed and the
// stop said only cleanup-after-runs-renew. A fence wait now names which limit
// ended it. With the defaults (pollSeconds 30, a fresh 180 s claim) the
// wait's own bound, intake.EvidenceRefreshWait(30) = 150 s, ends before the
// claim reserve (180 s - 15 s = 165 s), so a run-9-like wait stops as
// runs-renew-evidence-stale. claim-bound-stale is reachable on runs-renew only
// with pollSeconds >= 38 (a bound of 166 s or more) or a claim that
// expires_at capped below 180 s; the first case below uses such a short claim.
func TestFenceWaitNamesTheLimitThatEndedIt(t *testing.T) {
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
		// Defaults: a fresh 180 s claim; the bound for pollSeconds 30 (150 s)
		// and 37 (164 s) ends first, 38 (166 s) passes the 165 s reserve.
		for poll, want := range map[int]string{30: renewEvidenceStale, 37: renewEvidenceStale, 38: renewClaimBoundStale} {
			claimEnd := time.Now().Add(180 * time.Second)
			_, e := wait(windowBound(time.Time{}, window), func() time.Time { return claimEnd }, staleProofs(intake.EvidenceRefreshWait(poll), -1, nil, &checks))
			if stage, _ := windowOr(renewalStop{proofCause(e)}, window, "runs-renew"); stage != "runs-renew-"+want {
				t.Fatal("default claim", poll, stage)
			}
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

// The renewal and fence decisions (issue #1861): every refusal names its
// cause on the stage the controller derives from it, and still refuses as
// verification.ErrVerification; a fence's limit refusal stays as it is.
func TestRenewalAndFenceNameTheirCause(t *testing.T) {
	c := verification.Command{CandidateID: "current"}
	held := func() error { return nil }
	stage := func(e error) string { return renewalStage("runs-renew", e) }
	limit := fenceLimitReached{at: time.Now()}
	for name, tc := range map[string]struct {
		current verification.Command
		proof   error
		check   func() error
		want    string
	}{
		"stale at the claim reserve": {proof: evidenceWaitLimited{evidenceStale{wait: time.Minute}}, check: held, want: "runs-renew-claim-bound-stale"},
		"stale at its own bound":     {proof: evidenceStale{wait: time.Minute}, check: held, want: "runs-renew-evidence-stale"},
		"issue observation":          {proof: issueObservationStale{}, check: held, want: "runs-renew-issue-observation-stale"},
		"unavailable":                {proof: store.ErrObservationUnavailable, check: held, want: "runs-renew-evidence-unavailable"},
		"refused":                    {proof: verification.ErrVerification, check: held, want: "runs-renew-proof-refused"},
		"another command":            {current: verification.Command{CandidateID: "other"}, check: held, want: "runs-renew-proof-changed"},
		"claim lost":                 {current: c, check: func() error { return store.ErrVerificationClaimLost }, want: "runs-renew-claim-lost"},
		"claim unavailable":          {current: c, check: func() error { return store.ErrExecution }, want: "runs-renew-claim-unavailable"},
	} {
		e := fenceOutcome(tc.current, c, tc.proof, tc.check)
		if !errors.Is(e, verification.ErrVerification) || stage(e) != tc.want {
			t.Errorf("fence %s: %q %v", name, stage(e), e)
		}
	}
	checked := false
	if e := fenceOutcome(verification.Command{}, c, verification.ErrVerification, func() error { checked = true; return nil }); e == nil || checked {
		t.Error("the claim was checked after a refused proof")
	}
	if e := fenceOutcome(c, c, nil, held); e != nil {
		t.Error("a current proof and a held claim refused", e)
	}
	// The limit's refusal passes as is, so windowOr can still name the
	// window; on its own it is no-wait-stale.
	if e := fenceOutcome(verification.Command{}, c, limit, held); e != error(limit) || stage(e) != "runs-renew-no-wait-stale" {
		t.Error("the limit's refusal was not passed on", e)
	}

	renewed, fenced := 0, 0
	fence := func() error { fenced++; return renewalStop{renewProofRefused} }
	if e := renewThenFence(151*time.Second, func() error { renewed++; return nil }, fence); e != nil || renewed+fenced != 0 {
		t.Error("renewed with more than 150 s left", e)
	}
	for cause, err := range map[string]error{renewClaimLost: store.ErrVerificationClaimLost, renewClaimUnavailable: context.DeadlineExceeded} {
		fenced = 0
		e := renewThenFence(150*time.Second, func() error { return err }, fence)
		if stage(e) != "runs-renew-"+cause || !errors.Is(e, verification.ErrVerification) || fenced != 0 {
			t.Errorf("failed renewal %s: %q %d", cause, stage(e), fenced)
		}
	}
	fenced = 0
	if e := renewThenFence(time.Second, func() error { return nil }, fence); stage(e) != "runs-renew-proof-refused" || fenced != 1 {
		t.Error("renewal did not fence", stage(e), fenced)
	}
}

// runWithMailbox's closures need a cluster and a database
// (TestRealVerificationFlowFixture), so only their call sites are checked
// on the source: each delegates to the decisions tested above, and the
// renewal before the creates names its stage from the refusal.
func TestRenewalAndFenceUseTheNamedDecisions(t *testing.T) {
	src, err := os.ReadFile("controller.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(src)
	for _, want := range []string{
		"return fenceOutcome(current, c, e, func() error { return db.CheckVerificationClaim(ctx, claim) })",
		"return renewThenFence(time.Until(claim.Until), func() error {\n\t\t\t\trenewed, e := db.RenewVerificationClaim(ctx, claim)",
		"if renewed := renew(); renewed != nil {\n\t\t\tstage = renewalStage(\"runs-renew\", renewed)",
		"\tstage = renewalStage(stage, e)\n\treturn stage, ControllerError{stage}\n}",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("controller lost %q", want)
		}
	}
}

// currentProof's tail (finishProof) names an issue observation refusal only
// once every other check passed, refuses on every path of that branch, and
// never waits for it (issue #1861). The snapshot, its error and the policy
// loader are injected; the rest is the production code.
func TestFinishProofRefusesAStaleIssueObservation(t *testing.T) {
	project.SetInstalled(nil)
	t.Cleanup(func() { project.SetInstalled(nil) })
	p := authority.Policy{Version: "v1", Repository: project.Homedir}
	config := intake.Config{Version: 1, Repository: project.Homedir, PollSeconds: 30}
	profile := strings.Repeat("a", 64)
	c := verification.Command{Repository: project.Homedir, IssueNumber: 5, IssueRevision: strings.Repeat("b", 64)}
	candidate := store.VerificationCandidate{WorkItem: "11111111-1111-4111-8111-111111111111"}
	snapshot := intake.Snapshot{Repository: project.Homedir, Revision: c.IssueRevision}
	snapshot.Issue.Body = "AI-SDLC validation recipe: " + verification.LocaleRecipe
	type fixture struct {
		ctx      context.Context
		snapshot intake.Snapshot
		load     PolicyLoader
		reverify func(authority.Policy) error
	}
	base := func() fixture {
		return fixture{context.Background(), snapshot,
			func() (authority.Policy, intake.Config, string, error) { return p, config, profile, nil },
			func(authority.Policy) error { return nil }}
	}
	run := func(f fixture, snapErr error) (verification.Command, store.VerificationCandidate, intake.Snapshot, error) {
		return finishProof(f.ctx, c, candidate, f.snapshot, snapErr, p, config, profile, f.load, f.reverify)
	}
	// The fixture is a valid proof: no snapshot error accepts it, and
	// repository staleness asks for the evidence wait.
	if got, gotCandidate, gotSnapshot, err := run(base(), nil); err != nil || got != c || gotCandidate.WorkItem != candidate.WorkItem || gotSnapshot.Revision != c.IssueRevision {
		t.Fatal("fixture is not a valid proof", err)
	}
	var wait interface{ EvidenceWait() time.Duration }
	if _, _, _, err := run(base(), execution.ErrSnapshotStale); !errors.As(err, &wait) || wait.EvidenceWait() != 150*time.Second {
		t.Fatal("repository staleness", err)
	}

	// Any other snapshot error (a changed snapshot) rejects, unnamed.
	if _, _, _, err := run(base(), execution.ErrAuthority); !errors.Is(err, verification.ErrVerification) || errors.As(err, new(issueObservationStale)) || errors.As(err, &wait) {
		t.Fatal("changed snapshot", err)
	}

	// A13: a stale observation with every other check passing is never
	// accepted: it is a rejection, never unavailable, and returns no proof.
	got, gotCandidate, gotSnapshot, err := run(base(), execution.ErrIssueObservationStale)
	if err == nil || !errors.Is(err, verification.ErrVerification) || errors.Is(err, store.ErrObservationUnavailable) ||
		got != (verification.Command{}) || gotCandidate.WorkItem != "" || gotSnapshot.Revision != "" {
		t.Errorf("A13: stale issue observation accepted or not a rejection: %v", err)
	}
	if !errors.As(err, new(issueObservationStale)) {
		t.Errorf("stale issue observation not named: %v", err)
	}
	// A12: it is checked exactly once and never waits (no complete scan
	// refreshes it), unlike repository staleness.
	// A wait would pause at least once; the context bounds the test.
	bounded, stop := context.WithTimeout(context.Background(), time.Second)
	defer stop()
	checks, pauses := 0, 0
	_, err = awaitFreshProofPausing(bounded, farClaim, func() (verification.Command, error) {
		checks++
		cmd, _, _, err := run(base(), execution.ErrIssueObservationStale)
		return cmd, err
	}, func() { pauses++ })
	if checks != 1 || pauses != 0 || errors.As(err, &wait) || errors.Is(err, store.ErrObservationUnavailable) {
		t.Errorf("A12: stale issue observation waited or asked for a wait: checks=%d pauses=%d %v", checks, pauses, err)
	}

	changedPolicy := p
	changedPolicy.Autonomy = "changed"
	changedConfig := config
	changedConfig.PollSeconds = 31
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for name, tc := range map[string]struct {
		mutate func(*fixture)
		// unavailable is the repository-staleness result on the same
		// path; a stale issue observation always rejects (LOW-1).
		unavailable bool
	}{
		"changed revision": {mutate: func(f *fixture) { f.snapshot.Revision = strings.Repeat("c", 64) }},
		"no recipe marker": {mutate: func(f *fixture) { f.snapshot.Issue.Body = "" }},
		"changed policy": {mutate: func(f *fixture) {
			f.load = func() (authority.Policy, intake.Config, string, error) { return changedPolicy, config, profile, nil }
		}},
		"changed config": {mutate: func(f *fixture) {
			f.load = func() (authority.Policy, intake.Config, string, error) { return p, changedConfig, profile, nil }
		}},
		"changed profile": {mutate: func(f *fixture) {
			f.load = func() (authority.Policy, intake.Config, string, error) {
				return p, config, strings.Repeat("f", 64), nil
			}
		}},
		"receipt refused": {mutate: func(f *fixture) { f.reverify = func(authority.Policy) error { return verification.ErrVerification } }},
		"reload fails": {unavailable: true, mutate: func(f *fixture) {
			f.load = func() (authority.Policy, intake.Config, string, error) { return p, config, profile, errors.New("load") }
		}},
		"unbound manifest": {unavailable: true, mutate: func(f *fixture) {
			unbound := authority.Policy{Version: "v1", Repository: "example/service", ProjectSHA256: strings.Repeat("d", 64)}
			f.load = func() (authority.Policy, intake.Config, string, error) { return unbound, config, profile, nil }
		}},
		"context ended": {unavailable: true, mutate: func(f *fixture) { f.ctx = cancelled }},
	} {
		f := base()
		tc.mutate(&f)
		if _, _, _, err := run(f, execution.ErrIssueObservationStale); err == nil || !errors.Is(err, verification.ErrVerification) ||
			errors.As(err, new(issueObservationStale)) || errors.Is(err, store.ErrObservationUnavailable) {
			t.Errorf("stale issue observation with a changed proof (%s): %v", name, err)
		}
		// The same path under repository staleness is unchanged.
		if _, _, _, err := run(f, execution.ErrSnapshotStale); err == nil || errors.Is(err, store.ErrObservationUnavailable) != tc.unavailable || errors.As(err, &wait) {
			t.Errorf("repository staleness with a changed proof (%s): %v", name, err)
		}
	}
}
