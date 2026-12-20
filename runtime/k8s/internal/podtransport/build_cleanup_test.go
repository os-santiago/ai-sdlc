package podtransport

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

func TestBuildCleanupUsesOnlyOriginalUIDAndFreshCustody(t *testing.T) {
	for _, scenario := range []string{"absent", "original", "replaced", "delete-lost", "delete-forbidden", "stale-node", "stale-lease", "foreign-pvc-consumer", "remaining-task", "remaining-root", "unknown-create", "empty", "expired-authority"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { testBuildCleanup(t, scenario) })
		})
	}
}

func testBuildCleanup(t *testing.T, scenario string) {
	start := time.Now()
	deletes := 0
	r, _, _ := inMemory.buildResourceFixture(t, func(r *BuildResources, w http.ResponseWriter, req *http.Request) {
		if req.Method == "DELETE" {
			deletes++
			if req.URL.Path != runPath(r.runName("build")) {
				t.Errorf("cleanup DELETE after %s: unexpected target", time.Since(start))
			}
			var body map[string]any
			decodeErr := json.NewDecoder(req.Body).Decode(&body)
			preconditions, _ := body["preconditions"].(map[string]any)
			if decodeErr != nil || body["propagationPolicy"] != "Foreground" || len(body) != 4 || preconditions["uid"] != fixtureConfigUID {
				t.Errorf("cleanup DELETE after %s: missing finite UID CAS", time.Since(start))
			}
			if scenario == "delete-forbidden" {
				w.WriteHeader(403)
				return
			}
			if scenario == "replaced" {
				w.WriteHeader(409)
				return
			}
			if scenario == "delete-lost" {
				w.WriteHeader(500)
				return
			}
			w.WriteHeader(202)
			return
		}
		if req.Method != "GET" {
			t.Errorf("cleanup after %s: execution effect during cleanup", time.Since(start))
		}
		if obj := syntheticSlotResponse(r, req.URL.Path); obj != nil {
			if scenario == "stale-node" && strings.Contains(req.URL.Path, "/nodes/") {
				obj["metadata"].(map[string]any)["uid"] = fixtureOtherUID
			}
			if scenario == "stale-lease" && strings.Contains(req.URL.Path, "/leases/") {
				obj["spec"].(map[string]any)["renewTime"] = time.Now().Add(-time.Minute).Format(time.RFC3339Nano)
			}
			_ = json.NewEncoder(w).Encode(obj)
			return
		}
		if strings.HasSuffix(req.URL.Path, "/taskruns") || strings.HasSuffix(req.URL.Path, "/pods") {
			version, kind, _, _ := buildListType(req.URL.Path)
			items := []any{}
			if scenario == "foreign-pvc-consumer" && strings.HasSuffix(req.URL.Path, "/pods") {
				items = append(items, map[string]any{"metadata": map[string]any{"uid": fixtureOtherUID}, "spec": map[string]any{"volumes": []any{map[string]any{"persistentVolumeClaim": map[string]any{"claimName": r.slot.PVC}}}}})
			}
			if scenario == "remaining-task" && strings.HasSuffix(req.URL.Path, "/taskruns") {
				items = append(items, map[string]any{"metadata": map[string]any{"ownerReferences": []any{map[string]any{"kind": "PipelineRun", "uid": fixtureConfigUID}}}})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"apiVersion": version, "kind": kind, "metadata": map[string]any{}, "items": items})
			return
		}
		if req.URL.Path == runPath(r.runName("build")) {
			if scenario == "remaining-root" {
				_ = json.NewEncoder(w).Encode(runResponse(r, "build"))
				return
			}
			w.WriteHeader(404)
			return
		}
		t.Errorf("cleanup GET after %s: unexpected path %s", time.Since(start), req.URL.Path)
		w.WriteHeader(500)
	})
	claim := store.BuildClaim{ID: r.command.ID(), Token: fixtureConfigUID, SlotID: r.slot.ID(), SlotDigest: r.slot.Digest()}
	original := store.BuildCleanup{Claim: claim, Slot: r.slot, Resources: []store.CleanupResource{{Kind: "build", Name: r.runName("build"), UID: fixtureConfigUID}}}
	if scenario == "unknown-create" {
		original.UnknownCreate = true
	}
	if scenario == "empty" {
		original.Resources = nil
	}
	if scenario == "expired-authority" {
		r.compiled.ExpiresAt = time.Now().Add(-time.Hour)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	proof, err := cleanupBuildResources(ctx, r.client, original)
	// A canceled request can return before the DELETE handler finishes.
	synctest.Wait()
	good := scenario == "absent" || scenario == "original" || scenario == "empty" || scenario == "expired-authority"
	if good != (err == nil) {
		t.Fatalf("cleanup after %s: want success=%v err=%v context=%v", time.Since(start), good, err, ctx.Err())
	}
	if good && (proof.ObservedAbsentAt == 0 || proof.BuildID != claim.ID || proof.UnknownCreate) {
		t.Fatalf("cleanup after %s: invalid cleanup proof", time.Since(start))
	}
	if deletes != len(original.Resources) {
		t.Fatalf("cleanup DELETE after %s: got %d calls, want %d", time.Since(start), deletes, len(original.Resources))
	}
	// Only a live root, task or PVC consumer should exhaust the poll budget.
	pending := scenario == "remaining-root" || scenario == "remaining-task" || scenario == "foreign-pvc-consumer"
	if pending != (err == context.DeadlineExceeded) || (!pending && ctx.Err() != nil) {
		t.Fatalf("cleanup poll after %s: pending=%v err=%v context=%v", time.Since(start), pending, err, ctx.Err())
	}
}
