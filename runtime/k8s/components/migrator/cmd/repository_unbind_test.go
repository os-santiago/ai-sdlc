package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// Malformed input, documents that do not bind one repository and a policy
// that is not frozen are refused before any database is opened, echoing
// nothing.
func TestRepositoryUnbindRejectsMalformedPrivateInput(t *testing.T) {
	policy, config, parsed, _ := connectionFixture(t, "example/ai-sdlc-eval-go")
	_, otherConfig, _, _ := connectionFixture(t, "example/home")
	base := map[string]any{"databaseURL": "postgres://private-sentinel@[invalid", "policyJSON": policy, "intakeConfigJSON": config,
		"actor": "repository-disconnect", "reason": "unbind 0123"}
	with := func(key string, value any) string {
		fields := map[string]any{}
		for k, v := range base {
			fields[k] = v
		}
		if value == nil {
			delete(fields, key)
		} else {
			fields[key] = value
		}
		return connectionInput(fields)
	}
	for _, input := range []string{`{}`, `null`, strings.Repeat(" ", 256*1024+1), with("databaseURL", ""), with("policyJSON", "{}"),
		with("intakeConfigJSON", otherConfig), with("actor", "-x"), with("reason", "a\nb"), with("extra", 1), with("reason", nil), connectionInput(base)} {
		var output bytes.Buffer
		err := unbindRepository(strings.NewReader(input), &output)
		if err == nil || err.Error() != "repository unbind denied" || output.Len() != 0 || strings.Contains(err.Error(), "sentinel") {
			t.Fatal("invalid unbind input leaked or succeeded", err)
		}
	}
	// The record names the frozen policy the unbound runtime keeps: an
	// unfrozen one is refused with its own suffix, before the database.
	parsed.Freeze = false
	unfrozen, _ := json.Marshal(parsed)
	var output bytes.Buffer
	if err := unbindRepository(strings.NewReader(with("policyJSON", string(unfrozen))), &output); err == nil ||
		err.Error() != "repository unbind denied: not-frozen" || output.Len() != 0 {
		t.Fatal("an unfrozen policy was not refused as such", err)
	}
}

// Against a real database: the unbind of a repository the installation is
// not bound to is refused (": not-bound"), as is one with work in flight
// (": busy"); the bound repository unbinds once, the report names the frozen
// binding, and inspect-repository-binding reports the installation unbound.
func TestRepositoryUnbindAgainstRealDatabase(t *testing.T) {
	connection := os.Getenv("AI_SDLC_TEST_DATABASE_URL")
	if connection == "" {
		t.Skip("requires disposable PostgreSQL")
	}
	ctx := context.Background()
	db, err := store.Open(ctx, connection)
	if err != nil {
		t.Fatal("fixture unavailable")
	}
	defer db.Close()
	if err = db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	suffix := strings.ReplaceAll(store.NewID(), "-", "")[:8]
	home, departing := "unbind/home-"+suffix, "unbind/ai-sdlc-eval-"+suffix
	homePolicy, homeConfig, _, _ := connectionFixture(t, home)
	evalPolicy, evalConfig, evalParsed, evalIntake := connectionFixture(t, departing)
	run := func(command func(io *strings.Reader, out *bytes.Buffer) error, input map[string]any) (bytes.Buffer, error) {
		t.Helper()
		var out bytes.Buffer
		err := command(strings.NewReader(connectionInput(input)), &out)
		if err != nil && out.Len() != 0 {
			t.Fatal("a refused command wrote output")
		}
		return out, err
	}
	record := func(io *strings.Reader, out *bytes.Buffer) error { return recordRepositoryConnection(io, out) }
	unbind := func(io *strings.Reader, out *bytes.Buffer) error { return unbindRepository(io, out) }
	inspect := func() RepositoryBindingReport {
		t.Helper()
		out, err := run(func(io *strings.Reader, out *bytes.Buffer) error { return inspectRepositoryBinding(io, out) },
			map[string]any{"databaseURL": connection, "repository": departing, "intakeConfigJSON": evalConfig})
		if err != nil {
			t.Fatal(err)
		}
		var report RepositoryBindingReport
		if err := json.Unmarshal(out.Bytes(), &report); err != nil {
			t.Fatal(err)
		}
		return report
	}
	evalInput := map[string]any{"databaseURL": connection, "policyJSON": evalPolicy, "intakeConfigJSON": evalConfig,
		"actor": "repository-disconnect", "reason": "unbind"}
	count := func(state string) int {
		t.Helper()
		var n int
		if err := db.Pool.QueryRowContext(ctx, `SELECT count(*) FROM public.repository_connections WHERE repository=$1 AND state=$2`, departing, state).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// The installation is bound to home: the evaluation repository is not
	// bound.
	if _, err := run(record, map[string]any{"databaseURL": connection, "policyJSON": homePolicy, "intakeConfigJSON": homeConfig,
		"actor": "repository-rotate", "reason": "test"}); err != nil {
		t.Fatal(err)
	}
	if _, err := run(unbind, evalInput); err == nil || err.Error() != "repository unbind denied: not-bound" || count(store.RepositoryUnbound) != 0 {
		t.Fatal("an unbind of a repository not bound was not refused unchanged", err)
	}
	if _, err := run(record, map[string]any{"databaseURL": connection, "policyJSON": evalPolicy, "intakeConfigJSON": evalConfig,
		"actor": "repository-rotate", "reason": "test"}); err != nil {
		t.Fatal(err)
	}
	if report := inspect(); !report.Bound {
		t.Fatal("a bound installation reported unbound")
	}
	// Work in flight: a stop comment still to be sent.
	tx, err := db.Pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.ExecContext(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO public.stop_feedback(repository,issue_number,work_item_uuid,attempt,intake_generation,stage,stop,stopped_at)
 VALUES($1,7,gen_random_uuid(),1,1,'verification','verification-stopped',clock_timestamp())`, departing); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := run(unbind, evalInput); err == nil || err.Error() != "repository unbind denied: busy" || count(store.RepositoryUnbound) != 0 {
		t.Fatal("an unbind with work in flight was not refused unchanged", err)
	}
	if _, err := db.Pool.ExecContext(ctx, `DELETE FROM public.stop_feedback WHERE repository=$1`, departing); err != nil {
		t.Fatal(err)
	}
	out, err := run(unbind, evalInput)
	if err != nil {
		t.Fatal(err)
	}
	var report RepositoryDisconnectReport
	if err := authority.DecodeStrict(out.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if !evalParsed.Freeze || report != (RepositoryDisconnectReport{Version: RepositoryUnbindVersion, State: store.RepositoryUnbound, Repository: departing,
		AuthorityRevision: evalParsed.Revision(), ProjectSHA256: evalParsed.ProjectSHA256, IntakeDigest: evalIntake.Digest()}) || count(store.RepositoryUnbound) != 1 {
		t.Fatal("unbind report", report)
	}
	if strings.Contains(out.String(), connection) {
		t.Fatal("the report echoed the connection")
	}
	binding := inspect()
	if binding.Bound || len(binding.Connections) == 0 || binding.Connections[0].State != store.RepositoryUnbound || binding.Connections[0].Repository != departing {
		t.Fatal("the inspection does not report the installation unbound", binding.Bound, binding.Connections)
	}
	if !strings.Contains(func() string { raw, _ := json.Marshal(binding); return string(raw) }(), `"bound":false`) {
		t.Fatal("the inspection report does not carry bound")
	}
	// Once unbound, a second unbind is refused.
	if _, err := run(unbind, evalInput); err == nil || err.Error() != "repository unbind denied: not-bound" || count(store.RepositoryUnbound) != 1 {
		t.Fatal("a second unbind was not refused", err)
	}
}
