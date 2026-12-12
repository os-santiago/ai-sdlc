package store

import (
	"context"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/steptrace"
)

// Migration 0060 (#1003) upgrades a database at the 48-call schema (0053 to
// 0059 applied) with an allocation that spent the whole old cap: it keeps
// every row byte-identical, the schema refused 49 calls before and admits 64
// after, and the generation trace check follows steptrace.MaxSteps.
func TestModelCallCap64MigrationKeepsInstalledRows(t *testing.T) {
	// Omit 0060 and the later 0061 to 0070.
	db, _, source := upgradeFixture(t, 11)
	if source[len(source)-1].Filename != "0059_capture_refusal_reasons.sql" {
		t.Fatal("fixture is not the schema before 0060")
	}
	ctx := context.Background()
	if _, err := db.Pool.ExecContext(ctx, browserBridgeHistory); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Pool.ExecContext(ctx, `INSERT INTO model_allocations(id,work_item_uuid,attempt,pod_uid,max_calls,max_input_bytes,max_output_bytes,response_limit,expires_at,reserved_calls,reserved_input_bytes,reserved_output_bytes)
 VALUES('5b0a4bc2-6a8e-4e57-9d8c-0c2a0f0c0d48','37df2180-bfd2-402e-a973-16a2fb1c7737',2,'0f5c37b5-4cf9-4d5a-a3d3-6a3c1a4d9c48',48,6291456,12582912,262144,clock_timestamp()-interval '1 hour',48,6291456,12582912);
 INSERT INTO model_calls(allocation_id,sequence,request_sha256,input_bytes,response_limit,expires_at,state)
 VALUES('5b0a4bc2-6a8e-4e57-9d8c-0c2a0f0c0d48',48,repeat('c',64),131072,262144,clock_timestamp()-interval '1 hour','stopped')`); err != nil {
		t.Fatal(err)
	}
	snapshot := func() string {
		var s string
		if err := db.Pool.QueryRowContext(ctx, `SELECT concat_ws('|',
 (SELECT json_agg(t ORDER BY work_item_uuid)::text FROM model_budgets t),
 (SELECT json_agg(t ORDER BY id)::text FROM model_allocations t),
 (SELECT json_agg(t ORDER BY allocation_id,sequence)::text FROM model_calls t),
 (SELECT json_agg(t ORDER BY request_id)::text FROM execution_candidates t))`).Scan(&s); err != nil {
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
 VALUES('5b0a4bc2-6a8e-4e57-9d8c-0c2a0f0c0d48',` + sequence + `,repeat('d',64),1,262144,clock_timestamp()-interval '1 hour','stopped')`
	}
	// The trace check is read from the catalog: inserting a candidate needs a
	// full execution lineage, and the check is the column's only bound.
	traceCheck := func() string {
		var def string
		if err := db.Pool.QueryRowContext(ctx, `SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='execution_candidates_generation_trace_check'`).Scan(&def); err != nil {
			t.Fatal(err)
		}
		return def
	}
	if probe(allocation("49", "6291456", "12582912")) == nil || probe(allocation("48", "6291457", "12582912")) == nil || probe(call("49")) == nil || !strings.Contains(traceCheck(), "{0,48}") {
		t.Fatal("the schema before 0060 admitted more than 48 calls or steps")
	}
	before := snapshot()
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if snapshot() != before {
		t.Fatal("the migration changed installed rows")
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
	for _, table := range []string{"model_allocations", "repair_model_budgets", "external_repair_model_budgets"} {
		for column, bound := range map[string]string{"max_calls": "64", "max_input_bytes": "8388608", "max_output_bytes": "16777216"} {
			var def string
			if err := db.Pool.QueryRowContext(ctx, `SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname=$1`, table+"_"+column+"_check").Scan(&def); err != nil || !strings.Contains(def, "<= "+bound+")") {
				t.Fatal(table, column, def, err)
			}
		}
	}
	if def := traceCheck(); !strings.Contains(def, "{0,"+strconv.Itoa(steptrace.MaxSteps)+"}") || strings.Contains(def, "{0,48}") {
		t.Fatal("generation trace check", def)
	}
	// The migration's trace pattern admits the largest record steptrace
	// writes and refuses one more step, evaluated by PostgreSQL itself.
	raw, err := migrationsFS.ReadFile("migrations/0060_model_call_cap_64.sql")
	if err != nil {
		t.Fatal(err)
	}
	match := regexp.MustCompile(`generation_trace ~ '([^']+)'`).FindStringSubmatch(string(raw))
	if match == nil {
		t.Fatal("0060 has no generation trace pattern")
	}
	full := "9999:64:" + strings.Repeat("hf44", steptrace.MaxSteps)
	if _, err := steptrace.DecodeRecord(full); err != nil || len(full) != steptrace.MaxRecordBytes {
		t.Fatal("steptrace refused the largest record", len(full), err)
	}
	var admitted, refused bool
	if err := db.Pool.QueryRowContext(ctx, `SELECT $1 ~ $3, $2 ~ $3`, full, full+"hf44", match[1]).Scan(&admitted, &refused); err != nil || !admitted || refused {
		t.Fatal("generation trace pattern", admitted, refused, err)
	}
	// Reapplying is a no-op.
	if err := db.Migrate(ctx); err != nil || snapshot() != before {
		t.Fatal("repeated migration changed rows", err)
	}
}
