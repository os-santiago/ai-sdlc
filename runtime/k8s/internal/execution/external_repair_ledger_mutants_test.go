package execution_test

import (
	"context"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/execution"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// sourceReadyExternalChild prepares a derived child and runs its config, pod
// and source effects, stopping right before model activation.
func sourceReadyExternalChild(t *testing.T, f execution.RepairFixtureForTest, child externalChild) (*execution.Lifecycle, string) {
	t.Helper()
	ctx := context.Background()
	_, l := f.Prepare(t, child.command.ID())
	pod := store.NewID()
	for _, kind := range []string{"config", "pod", "source"} {
		if e := l.RunEffect(ctx, kind, func(_ context.Context, in execution.EffectInput) (store.LifecycleResult, error) {
			r := store.LifecycleResult{UID: pod}
			if kind == "config" {
				r.UID = store.NewID()
			}
			if kind == "source" {
				r.Digest = authority.Digest(in.Source)
				r.Bytes = len(in.Source)
			}
			return r, nil
		}); e != nil {
			t.Fatal(kind, e)
		}
	}
	return l, pod
}

func activateExternal(l *execution.Lifecycle, f execution.RepairFixtureForTest) (store.ModelScope, error) {
	return l.ActivateModel(context.Background(), func(context.Context) (execution.ModelPolicy, error) { return f.Runtime.Model, nil })
}

// The child's preparation and its allowance are bound to the start
// generation being exactly the previous attempt, by the journal's request
// rows and not only by the signed payloads.
func TestExternalRepairRequiresTheStartAsThePreviousAttempt(t *testing.T) {
	t.Run("preparation", func(t *testing.T) {
		f := execution.NewRepairFixtureForTest(t, false)
		child := deriveExternalChild(t, f, 15*time.Minute, nil)
		if e := deliverExecution(t, f, child.command); e != nil {
			t.Fatal(e)
		}
		if _, e := f.Admin.Pool.Exec(`UPDATE execution_requests SET attempt=3 WHERE id=$1`, f.Command.ID()); e != nil {
			t.Fatal(e)
		}
		if e := f.TryPrepare(child.command.ID()); e == nil {
			t.Fatal("a child was prepared from a start that is not its previous attempt")
		}
	})
	t.Run("allowance", func(t *testing.T) {
		f := execution.NewRepairFixtureForTest(t, false)
		child := deriveExternalChild(t, f, 15*time.Minute, nil)
		if e := deliverExecution(t, f, child.command); e != nil {
			t.Fatal(e)
		}
		l, _ := sourceReadyExternalChild(t, f, child)
		if _, e := f.Admin.Pool.Exec(`UPDATE execution_requests SET attempt=3 WHERE id=$1`, f.Command.ID()); e != nil {
			t.Fatal(e)
		}
		if _, e := activateExternal(l, f); e == nil {
			t.Fatal("the allowance was activated from a start that is not the previous attempt")
		}
	})
}

// Once active, the child's ledger binds its allocation's attempt and
// response limit and its request's attempt to the committed lineage: a
// changed row reserves no model call.
func TestExternalRepairLedgerBindsTheAllocation(t *testing.T) {
	for name, tamper := range map[string]string{
		"allocation attempt":        `UPDATE model_allocations SET attempt=3 WHERE id=$1`,
		"allocation response limit": `UPDATE model_allocations SET response_limit=response_limit-1 WHERE id=$1`,
		"request attempt":           `UPDATE execution_requests SET attempt=3 WHERE id=(SELECT request_id FROM execution_models WHERE allocation_id=$1)`,
		"control":                   ``,
	} {
		t.Run(name, func(t *testing.T) {
			f := execution.NewRepairFixtureForTest(t, false)
			child := deriveExternalChild(t, f, 15*time.Minute, nil)
			if e := deliverExecution(t, f, child.command); e != nil {
				t.Fatal(e)
			}
			l, pod := sourceReadyExternalChild(t, f, child)
			scope, e := activateExternal(l, f)
			if e != nil {
				t.Fatal(e)
			}
			if tamper != "" {
				if _, e = f.Admin.Pool.Exec(tamper, scope.AllocationID); e != nil {
					t.Fatal(e)
				}
			}
			request := []byte(`{"model":"fixture","messages":[{"role":"user","content":"external repair fixture"}]}`)
			reserved, e := f.Worker.ReserveModelCall(context.Background(), scope.AllocationID, pod, 1, request)
			ok := e == nil && reserved.Reason == "reserved"
			if ok != (tamper == "") {
				t.Fatal("reservation", name, reserved.Reason, e)
			}
		})
	}
}
