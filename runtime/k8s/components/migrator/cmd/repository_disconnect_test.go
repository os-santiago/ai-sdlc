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

// Malformed input, and documents that do not bind one repository, are
// refused with one message that echoes nothing, before any database is
// opened.
func TestRepositoryDisconnectRejectsMalformedPrivateInput(t *testing.T) {
	policy, config, _, _ := connectionFixture(t, "example/ai-sdlc-eval-go")
	_, otherConfig, _, _ := connectionFixture(t, "example/home")
	base := map[string]any{"databaseURL": "postgres://private-sentinel@[invalid", "policyJSON": policy, "intakeConfigJSON": config,
		"actor": "repository-rotate", "reason": "restore 0123"}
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
		with("intakeConfigJSON", otherConfig), with("actor", "-x"), with("reason", "a\nb"), with("extra", 1), connectionInput(base)} {
		var output bytes.Buffer
		err := disconnectRepository(strings.NewReader(input), &output)
		if err == nil || err.Error() != "repository disconnect denied" || output.Len() != 0 || strings.Contains(err.Error(), "sentinel") {
			t.Fatal("invalid disconnect input leaked or succeeded", err)
		}
	}
	_, homeConfig, _, _ := connectionFixture(t, "example/home")
	for _, input := range []string{`{}`, connectionInput(map[string]any{"databaseURL": "postgres://private-sentinel@[invalid",
		"repository": "example/home", "intakeConfigJSON": homeConfig}), connectionInput(map[string]any{"databaseURL": "x",
		"repository": "example/home", "intakeConfigJSON": homeConfig, "extra": 1}),
		// An intake configuration of another repository.
		connectionInput(map[string]any{"databaseURL": "x", "repository": "example/home", "intakeConfigJSON": config})} {
		var output bytes.Buffer
		err := inspectRepositoryBinding(strings.NewReader(input), &output)
		if err == nil || err.Error() != "repository binding inspection denied" || output.Len() != 0 {
			t.Fatal("invalid inspection input leaked or succeeded", err)
		}
	}
}

// Against a real database: a disconnect of the served repository is refused
// with ": served" and changes nothing; once the home connection is recorded
// it disconnects the departing repository and records it; the inspection
// reports the home's intake cursor and the connection history, newest first.
func TestRepositoryDisconnectAndInspectionAgainstRealDatabase(t *testing.T) {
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
	home, departing := "restore/home-"+suffix, "restore/ai-sdlc-eval-"+suffix
	homePolicy, homeConfig, _, homeIntake := connectionFixture(t, home)
	evalPolicy, evalConfig, evalParsed, evalIntake := connectionFixture(t, departing)
	record := func(policy, config string) {
		t.Helper()
		var out bytes.Buffer
		if err := recordRepositoryConnection(strings.NewReader(connectionInput(map[string]any{"databaseURL": connection, "policyJSON": policy,
			"intakeConfigJSON": config, "actor": "repository-rotate", "reason": "test"})), &out); err != nil {
			t.Fatal(err)
		}
	}
	disconnect := func() (RepositoryDisconnectReport, error) {
		var out bytes.Buffer
		err := disconnectRepository(strings.NewReader(connectionInput(map[string]any{"databaseURL": connection, "policyJSON": evalPolicy,
			"intakeConfigJSON": evalConfig, "actor": "repository-rotate", "reason": "restore"})), &out)
		var report RepositoryDisconnectReport
		if err == nil {
			if e := authority.DecodeStrict(out.Bytes(), &report); e != nil {
				t.Fatal(e)
			}
		} else if out.Len() != 0 {
			t.Fatal("a refused disconnect wrote output")
		}
		return report, err
	}
	count := func(state string) int {
		t.Helper()
		var n int
		if err := db.Pool.QueryRowContext(ctx, `SELECT count(*) FROM public.repository_connections WHERE repository=$1 AND state=$2`, departing, state).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// The installation serves the departing repository: rebind first.
	record(evalPolicy, evalConfig)
	if _, err := disconnect(); err == nil || err.Error() != "repository disconnect denied: served" || count("disconnected") != 0 {
		t.Fatal("a disconnect of the served repository was not refused unchanged", err)
	}
	record(homePolicy, homeConfig)
	report, err := disconnect()
	if err != nil {
		t.Fatal(err)
	}
	if report != (RepositoryDisconnectReport{Version: RepositoryDisconnectVersion, State: store.RepositoryDisconnected, Repository: departing,
		AuthorityRevision: evalParsed.Revision(), ProjectSHA256: evalParsed.ProjectSHA256, IntakeDigest: evalIntake.Digest()}) || count("disconnected") != 1 {
		t.Fatal("disconnect report", report)
	}
	// The home's cursor for its intake digest, with a watermark.
	if _, err := db.Pool.ExecContext(ctx, `INSERT INTO public.intake_cursors(repository,config_digest,watermark) VALUES($1,$2,now())`, home, homeIntake.Digest()); err != nil {
		t.Fatal(err)
	}
	inspect := func(intakeJSON string) RepositoryBindingReport {
		t.Helper()
		var out bytes.Buffer
		if err := inspectRepositoryBinding(strings.NewReader(connectionInput(map[string]any{"databaseURL": connection, "repository": home,
			"intakeConfigJSON": intakeJSON})), &out); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(out.String(), connection) {
			t.Fatal("the inspection echoed the connection")
		}
		var report RepositoryBindingReport
		if err := json.Unmarshal(out.Bytes(), &report); err != nil {
			t.Fatal(err)
		}
		return report
	}
	found := inspect(homeConfig)
	if found.Version != RepositoryBindingVersion || found.Repository != home || !found.Cursor.Present || !found.Cursor.HasWatermark || len(found.Stranded) != 0 {
		t.Fatal("inspection", found)
	}
	if len(found.Connections) < 3 || found.Connections[0].Repository != departing || found.Connections[0].State != store.RepositoryDisconnected ||
		found.Connections[1].Repository != home || found.Connections[1].State != store.RepositoryConnected {
		t.Fatal("the connection history is not newest first", found.Connections)
	}
	// Another intake configuration has no cursor: the intake would start over.
	otherIntake := homeIntake
	otherIntake.PollSeconds++
	rawOther, _ := json.Marshal(otherIntake)
	if other := inspect(string(rawOther)); other.Cursor.Present {
		t.Fatal("a cursor of another intake configuration was reported")
	}
	// An intake configuration of another repository is refused, even with a
	// reachable database: the digest would key another repository's cursor.
	var denied bytes.Buffer
	if err := inspectRepositoryBinding(strings.NewReader(connectionInput(map[string]any{"databaseURL": connection, "repository": departing,
		"intakeConfigJSON": homeConfig})), &denied); err == nil || err.Error() != "repository binding inspection denied" || denied.Len() != 0 {
		t.Fatal("an inspection with another repository's intake configuration ran", err)
	}
}
