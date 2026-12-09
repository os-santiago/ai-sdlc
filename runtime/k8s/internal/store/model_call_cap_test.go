package store

import (
	"context"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelmailbox"
)

// The per-allocation model call cap is 64 (#1003; 48 under #968) and the
// byte bounds are exactly 64 calls' worth of requests and reserved responses.
func TestModelCallCapBounds(t *testing.T) {
	if modelmailbox.MaxRequests != 64 || modelmailbox.MaxAllocationInputBytes != 8388608 || modelmailbox.MaxAllocationOutputBytes != 16777216 {
		t.Fatal("model call cap", modelmailbox.MaxRequests, modelmailbox.MaxAllocationInputBytes, modelmailbox.MaxAllocationOutputBytes)
	}
	top := ModelLimits{Calls: 64, InputBytes: 8388608, OutputBytes: 16777216}
	if !validModelLimits(top, modelmailbox.MaxRequests, modelmailbox.MaxAllocationInputBytes, modelmailbox.MaxAllocationOutputBytes) {
		t.Fatal("the cap was refused")
	}
	for name, l := range map[string]ModelLimits{
		"calls":  {Calls: 65, InputBytes: top.InputBytes, OutputBytes: top.OutputBytes},
		"input":  {Calls: 64, InputBytes: top.InputBytes + 1, OutputBytes: top.OutputBytes},
		"output": {Calls: 64, InputBytes: top.InputBytes, OutputBytes: top.OutputBytes + 1},
	} {
		if validModelLimits(l, modelmailbox.MaxRequests, modelmailbox.MaxAllocationInputBytes, modelmailbox.MaxAllocationOutputBytes) {
			t.Fatal("above the cap accepted:", name)
		}
	}
	ref := ModelCallRef{AllocationID: NewID(), PodUID: NewID(), Sequence: 64, RequestSHA256: strings.Repeat("a", 64)}
	if !validModelRef(ref) {
		t.Fatal("call 64 refused")
	}
	if ref.Sequence = 65; validModelRef(ref) {
		t.Fatal("call 65 accepted")
	}
}

// Migrations 0053 and 0060 upgrade an installed database at the original
// 32-call schema with existing model rows: they keep every row
// byte-identical, the schema refused 33 calls before and admits 64 after,
// and it still refuses 65 calls and bytes beyond 64 calls' worth.
func TestModelCallCapMigrationKeepsInstalledRows(t *testing.T) {
	// Omit 0053 and every later migration (0054 to 0069), so the fixture is
	// the schema right before 0053.
	db, _, source := upgradeFixture(t, 17)
	if source[len(source)-1].Filename != "0052_delivery_journal.sql" {
		t.Fatal("fixture is not the schema before 0053")
	}
	ctx := context.Background()
	if _, err := db.Pool.ExecContext(ctx, browserBridgeHistory); err != nil {
		t.Fatal(err)
	}
	// A second allocation at the old maximum, with its last possible call.
	if _, err := db.Pool.ExecContext(ctx, `INSERT INTO model_allocations(id,work_item_uuid,attempt,pod_uid,max_calls,max_input_bytes,max_output_bytes,response_limit,expires_at,reserved_calls,reserved_input_bytes,reserved_output_bytes)
 VALUES('5b0a4bc2-6a8e-4e57-9d8c-0c2a0f0c0d32','37df2180-bfd2-402e-a973-16a2fb1c7737',2,'0f5c37b5-4cf9-4d5a-a3d3-6a3c1a4d9c32',32,4194304,8388608,262144,clock_timestamp()-interval '1 hour',32,4194304,8388608);
 INSERT INTO model_calls(allocation_id,sequence,request_sha256,input_bytes,response_limit,expires_at,state)
 VALUES('5b0a4bc2-6a8e-4e57-9d8c-0c2a0f0c0d32',32,repeat('c',64),131072,262144,clock_timestamp()-interval '1 hour','stopped')`); err != nil {
		t.Fatal(err)
	}
	snapshot := func() string {
		var s string
		if err := db.Pool.QueryRowContext(ctx, `SELECT concat_ws('|',
 (SELECT json_agg(t ORDER BY work_item_uuid)::text FROM model_budgets t),
 (SELECT json_agg(t ORDER BY id)::text FROM model_allocations t),
 (SELECT json_agg(t ORDER BY allocation_id,sequence)::text FROM model_calls t))`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	// probe runs statement in a transaction it always rolls back.
	probe := func(statement string) error {
		tx, err := db.Pool.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		_, err = tx.ExecContext(ctx, statement)
		return err
	}
	allocation := func(calls, input, output string) string {
		return `INSERT INTO model_allocations(id,work_item_uuid,attempt,pod_uid,max_calls,max_input_bytes,max_output_bytes,response_limit,expires_at)
 VALUES(gen_random_uuid(),'37df2180-bfd2-402e-a973-16a2fb1c7737',3,gen_random_uuid(),` + calls + `,` + input + `,` + output + `,262144,clock_timestamp()+interval '1 hour')`
	}
	call := func(sequence string) string {
		return `INSERT INTO model_calls(allocation_id,sequence,request_sha256,input_bytes,response_limit,expires_at,state)
 VALUES('5b0a4bc2-6a8e-4e57-9d8c-0c2a0f0c0d32',` + sequence + `,repeat('d',64),1,262144,clock_timestamp()-interval '1 hour','stopped')`
	}
	if probe(allocation("33", "4194304", "8388608")) == nil || probe(allocation("32", "4194305", "8388608")) == nil || probe(call("33")) == nil {
		t.Fatal("the schema before 0053 admitted more than 32 calls")
	}
	before := snapshot()
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if snapshot() != before {
		t.Fatal("the migration changed installed model rows")
	}
	if err := probe(allocation("64", "8388608", "16777216")); err != nil {
		t.Fatal("the 64-call allocation was refused", err)
	}
	if err := probe(call("64")); err != nil {
		t.Fatal("call 64 was refused", err)
	}
	for name, statement := range map[string]string{
		"65 calls":     allocation("65", "8388608", "16777216"),
		"input bytes":  allocation("64", "8388609", "16777216"),
		"output bytes": allocation("64", "8388608", "16777217"),
		"call 65":      call("65"),
	} {
		if probe(statement) == nil {
			t.Fatal("above the cap admitted:", name)
		}
	}
	// The repair allowances need a full lineage to insert; their checks
	// carry the same bounds.
	for _, table := range []string{"model_allocations", "repair_model_budgets", "external_repair_model_budgets"} {
		for column, bound := range map[string]string{"max_calls": "64", "max_input_bytes": "8388608", "max_output_bytes": "16777216"} {
			var def string
			if err := db.Pool.QueryRowContext(ctx, `SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname=$1`, table+"_"+column+"_check").Scan(&def); err != nil || !strings.Contains(def, "<= "+bound+")") {
				t.Fatal(table, column, def, err)
			}
		}
	}
	// Reapplying is a no-op.
	if err := db.Migrate(ctx); err != nil || snapshot() != before {
		t.Fatal("repeated migration changed rows", err)
	}
}
