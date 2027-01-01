package verificationflow

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/verification"
)

func fastEvidenceRetry(t *testing.T) {
	t.Helper()
	previous := evidenceRetry
	evidenceRetry = 20 * time.Millisecond
	t.Cleanup(func() { evidenceRetry = previous })
}

// staleProofs answers a stale refusal for the first stale checks (forever when
// negative), then after.
func staleProofs(wait time.Duration, stale int, after error, checks *int) func() (verification.Command, error) {
	return func() (verification.Command, error) {
		*checks++
		if stale < 0 || *checks <= stale {
			return verification.Command{}, evidenceStale{wait: wait}
		}
		if after != nil {
			return verification.Command{}, after
		}
		return verification.Command{CandidateID: "current"}, nil
	}
}

func farClaim() time.Time { return time.Now().Add(time.Hour) }

// A stale-evidence refusal is unavailable evidence, never a rejection, so a
// queued verification, review or repair handoff is observed again instead of
// rejected; it still refuses every step that needs a current proof.
func TestEvidenceStaleIsUnavailableWithItsBound(t *testing.T) {
	err := error(evidenceStale{wait: 150 * time.Second})
	var bounded interface{ EvidenceWait() time.Duration }
	if !errors.Is(err, store.ErrObservationUnavailable) || errors.Is(err, verification.ErrVerification) || !errors.As(err, &bounded) || bounded.EvidenceWait() != 150*time.Second {
		t.Fatal(err)
	}
}

// Observed on the beta cluster: an import fence during a GitHub 5xx blip saw
// stale evidence and stopped the run at once (candidate-import-fence). The
// fence now checks again until a complete intake scan refreshes the evidence,
// and continues with the current proof.
func TestAwaitFreshProofContinuesOnceEvidenceIsFresh(t *testing.T) {
	fastEvidenceRetry(t)
	checks := 0
	c, err := awaitFreshProof(context.Background(), farClaim, staleProofs(time.Second, 3, nil, &checks))
	if err != nil || c.CandidateID != "current" || checks != 4 {
		t.Fatalf("err=%v checks=%d", err, checks)
	}
}

// Evidence that stays stale ends the wait at the refusal's own bound with the
// stale refusal, which the fence turns into its usual stop.
func TestAwaitFreshProofStaysStaleUntilItsBound(t *testing.T) {
	fastEvidenceRetry(t)
	checks := 0
	started := time.Now()
	_, err := awaitFreshProof(context.Background(), farClaim, staleProofs(300*time.Millisecond, -1, nil, &checks))
	if took := time.Since(started); !errors.As(err, new(evidenceStale)) || took < 250*time.Millisecond || took > 2*time.Second || checks < 3 {
		t.Fatalf("err=%v took=%v checks=%d", err, took, checks)
	}
}

// Every other refusal, including one that replaces stale evidence partway
// through the wait (a changed snapshot, policy or receipt), ends it at once.
func TestAwaitFreshProofOtherRefusalsDoNotWait(t *testing.T) {
	fastEvidenceRetry(t)
	for name, tc := range map[string]struct {
		check  func(*int) func() (verification.Command, error)
		checks int
		want   error
	}{
		"rejected": {func(c *int) func() (verification.Command, error) {
			return staleProofs(time.Minute, 0, verification.ErrVerification, c)
		}, 1, verification.ErrVerification},
		"unavailable": {func(c *int) func() (verification.Command, error) {
			return staleProofs(time.Minute, 0, store.ErrObservationUnavailable, c)
		}, 1, store.ErrObservationUnavailable},
		"changed-during-wait": {func(c *int) func() (verification.Command, error) {
			return staleProofs(time.Minute, 2, verification.ErrVerification, c)
		}, 3, verification.ErrVerification},
		"stale-without-a-bound": {func(c *int) func() (verification.Command, error) {
			return staleProofs(0, -1, nil, c)
		}, 1, store.ErrObservationUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			checks := 0
			started := time.Now()
			_, err := awaitFreshProof(context.Background(), farClaim, tc.check(&checks))
			if !errors.Is(err, tc.want) || checks != tc.checks || time.Since(started) > time.Second {
				t.Fatalf("err=%v checks=%d took=%v", err, checks, time.Since(started))
			}
		})
	}
}

// The wait never outlives the claim (less its reserve) or the context, and
// never renews the claim: whatever the refusal's bound, it ends there.
func TestAwaitFreshProofEndsBeforeTheClaimAndAtTheContext(t *testing.T) {
	fastEvidenceRetry(t)
	checks := 0
	until := time.Now().Add(evidenceClaimReserve + 300*time.Millisecond)
	started := time.Now()
	_, err := awaitFreshProof(context.Background(), func() time.Time { return until }, staleProofs(time.Hour, -1, nil, &checks))
	if took := time.Since(started); !errors.As(err, new(evidenceStale)) || took < 250*time.Millisecond || took > 2*time.Second {
		t.Fatalf("claim did not bound the wait: err=%v took=%v", err, took)
	}
	checks = 0
	expired := time.Now().Add(evidenceClaimReserve / 2)
	if _, err = awaitFreshProof(context.Background(), func() time.Time { return expired }, staleProofs(time.Hour, -1, nil, &checks)); checks != 1 {
		t.Fatalf("waited within the claim reserve: err=%v checks=%d", err, checks)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	checks = 0
	started = time.Now()
	if _, err = awaitFreshProof(ctx, farClaim, staleProofs(time.Hour, -1, nil, &checks)); !errors.As(err, new(evidenceStale)) || time.Since(started) > time.Second || ctx.Err() == nil {
		t.Fatalf("context did not end the wait: err=%v", err)
	}
}

// runWithMailbox's fence waits through awaitFreshProof around CurrentProof and
// still checks the claim, so every fence call (import, create, collect, the
// results) shares the bounded wait.
func TestRunWithMailboxFenceWaitsForFreshEvidence(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "controller.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	ast.Inspect(file, func(n ast.Node) bool {
		assign, ok := n.(*ast.AssignStmt)
		if !ok || len(assign.Lhs) != 1 || len(assign.Rhs) != 1 {
			return true
		}
		// fence is fenceBy without an extra limit; fenceBy waits through
		// fenceWait.
		if id, ok := assign.Lhs[0].(*ast.Ident); !ok || id.Name != "fenceBy" {
			return true
		}
		calls := map[string]bool{}
		ast.Inspect(assign.Rhs[0], func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				switch fn := call.Fun.(type) {
				case *ast.Ident:
					calls[fn.Name] = true
				case *ast.SelectorExpr:
					calls[fn.Sel.Name] = true
				}
			}
			return true
		})
		found = calls["fenceWait"] && calls["CurrentProof"] && calls["CheckVerificationClaim"]
		return false
	})
	// fenceWait holds the bounded wait itself.
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == "fenceWait" {
			waits := false
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok {
					if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "awaitFreshProofPausing" {
						waits = true
					}
				}
				return true
			})
			found = found && waits
		}
	}
	if !found {
		t.Fatal("the verification fence does not wait for fresh evidence through awaitFreshProof")
	}
}

// A limit at or before now (fenceBy(time.Now())) means no evidence wait: one
// check, and a stale refusal is returned at once, as before the wait existed.
func TestAwaitFreshProofWithAPastLimitDoesNotWait(t *testing.T) {
	fastEvidenceRetry(t)
	checks := 0
	start := time.Now()
	_, err := awaitFreshProof(context.Background(), time.Now, staleProofs(time.Minute, -1, nil, &checks))
	var stale interface{ EvidenceWait() time.Duration }
	if !errors.As(err, &stale) || checks != 1 || time.Since(start) > 500*time.Millisecond {
		t.Fatalf("err %v after %d checks in %s", err, checks, time.Since(start))
	}
}

// Between creating the test pods and importing every run, a ready runner may
// be waiting only repositorytests.ReadySeconds for its import marker, so no
// fence or renewal in that window may wait for fresh evidence: the runs loop
// renews and fences only through noWaitUntilImported (bounded by the
// verification window), and test pods are
// created with a no-wait fence.
func TestNoEvidenceWaitWhileRunsAwaitTheirImport(t *testing.T) {
	src, err := os.ReadFile("controller.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(src)
	from := strings.Index(text, "imported, finished := map[string]bool{}, map[string]bool{}")
	to := strings.Index(text, `stage = "results"`)
	if from < 0 || to < from {
		t.Fatal("runs loop not found")
	}
	loop := text[from:to]
	for _, banned := range []string{"renew()", "fence()"} {
		if strings.Contains(loop, banned) {
			t.Fatalf("the runs loop calls %s, which may wait past a runner's marker wait", banned)
		}
	}
	// windowLimit is noWaitUntilImported bounded by the window (issue #1852,
	// windowBound keeps a no-wait limit).
	for _, want := range []string{"windowLimit := func() time.Time { return windowBound(noWaitUntilImported(), window) }", "renewBy(windowLimit())", "limit := windowLimit()", "fenceBy(limit)"} {
		if !strings.Contains(loop, want) {
			t.Fatalf("the runs loop lost %q", want)
		}
	}
	// Each loop step's refusal reaches windowOr, which names the window only
	// for the window's own refusal of an evidence wait, and fenceBy passes
	// that refusal on (issue #1852 review).
	for want, n := range map[string]int{
		`windowOr(renewed, window, "runs-renew")`:          1,
		`windowOr(renewed, window, stage+"-import-renew")`: 2,
		`windowOr(fenced, window, stage+"-import-fence")`:  1,
		"windowOr(": 4,
	} {
		if got := strings.Count(loop, want); got != n {
			t.Fatalf("the runs loop has %d of %q, want %d", got, want, n)
		}
	}
	// fenceOutcome passes the limit's refusal on (TestRenewalAndFenceNameTheirCause).
	if !strings.Contains(text, "return fenceOutcome(current, c, e, func() error { return db.CheckVerificationClaim(ctx, claim) })") {
		t.Fatal("fenceBy drops the limit refusal")
	}
	if !strings.Contains(text, `createFence := func() error { return fenceBy(time.Now()) }`) {
		t.Fatal("creates must use a no-wait fence")
	}
}
