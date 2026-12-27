package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

type homeCommand struct {
	name   string
	run    func(*strings.Reader, *bytes.Buffer) error
	denied string
	fields map[string]any
}

func homeCommands() []homeCommand {
	url, digest := "postgres://private-sentinel@[invalid", strings.Repeat("d", 64)
	return []homeCommand{
		{"inspect-repository-home", func(r *strings.Reader, w *bytes.Buffer) error { return inspectRepositoryHome(r, w) },
			"repository home inspection denied", map[string]any{"databaseURL": url, "planDigest": digest}},
		{"record-home-genesis", func(r *strings.Reader, w *bytes.Buffer) error { return recordHomeGenesis(r, w) },
			"repository home genesis denied", map[string]any{"databaseURL": url, "repository": "example/home", "optionsDigest": strings.Repeat("e", 64),
				"connectionID": "", "actor": "gh:operator", "reason": "genesis"}},
		{"register-home-plan", func(r *strings.Reader, w *bytes.Buffer) error { return registerHomePlan(r, w) },
			"repository home plan registration denied", map[string]any{"databaseURL": url, "planDigest": digest, "target": "example/b", "actor": "gh:operator"}},
		{"abort-home-plan", func(r *strings.Reader, w *bytes.Buffer) error { return abortHomePlan(r, w) },
			"repository home plan abort denied", map[string]any{"databaseURL": url, "planDigest": digest}},
		{"set-repository-home", func(r *strings.Reader, w *bytes.Buffer) error { return setRepositoryHome(r, w) },
			"repository set-home denied", map[string]any{"databaseURL": url, "planDigest": digest, "manifestSHA256": strings.Repeat("f", 64),
				"optionsDigest": strings.Repeat("e", 64)}},
	}
}

// Every home command reads exactly its fields from private stdin: a missing,
// unknown or empty-URL field, a trailing document, null or oversized input
// is refused with the plain denial (no suffix, nothing echoed, no output);
// the complete request reaches the store, whose unreachable database is
// refused the same way.
func TestRepositoryHomeRejectsMalformedPrivateInput(t *testing.T) {
	for _, c := range homeCommands() {
		with := func(key string, value any) string {
			fields := map[string]any{}
			for k, v := range c.fields {
				fields[k] = v
			}
			if value == nil {
				delete(fields, key)
			} else {
				fields[key] = value
			}
			return connectionInput(fields)
		}
		inputs := []string{`{}`, `null`, strings.Repeat(" ", 16*1024+1), with("databaseURL", ""), with("extra", 1),
			connectionInput(c.fields) + `{}`, connectionInput(c.fields)}
		for key := range c.fields {
			inputs = append(inputs, with(key, nil))
		}
		for _, input := range inputs {
			var out bytes.Buffer
			err := c.run(strings.NewReader(input), &out)
			if err == nil || err.Error() != c.denied || out.Len() != 0 || strings.Contains(err.Error(), "sentinel") {
				t.Fatal(c.name, "invalid input leaked, carried a suffix or succeeded:", err)
			}
		}
	}
}

// With a reachable database, a request that is complete but for strictness
// (an unknown field) is refused before the store is called: the plain
// denial, no output, nothing written. A lenient decode would reach the
// store, which would answer (an inspection), write (a genesis) or refuse
// with a named suffix.
func TestRepositoryHomeStrictDecodeReachesNoStore(t *testing.T) {
	connection := os.Getenv("AI_SDLC_TEST_DATABASE_URL")
	if connection == "" {
		t.Skip("requires disposable PostgreSQL")
	}
	db := homeDatabase(t, connection)
	for _, c := range homeCommands() {
		fields := map[string]any{"extra": 1}
		for k, v := range c.fields {
			fields[k] = v
		}
		fields["databaseURL"] = connection
		var out bytes.Buffer
		err := c.run(strings.NewReader(connectionInput(fields)), &out)
		if err == nil || err.Error() != c.denied || out.Len() != 0 {
			t.Fatal(c.name, "an unknown field reached the store:", err)
		}
		// Twin: the same request without the unknown field reaches it.
		delete(fields, "extra")
		out.Reset()
		err = c.run(strings.NewReader(connectionInput(fields)), &out)
		if err != nil && err.Error() == c.denied {
			t.Fatal(c.name, "the complete request did not reach the store")
		}
		if c.name == "record-home-genesis" {
			// The twin recorded a genesis: start over for the next command.
			if _, err := db.Pool.ExecContext(context.Background(), emptyHomeTables); err != nil {
				t.Fatal(err)
			}
		}
	}
	var revisions int
	if err := db.Pool.QueryRowContext(context.Background(), `SELECT count(*) FROM repository_home_revisions`).Scan(&revisions); err != nil || revisions != 0 {
		t.Fatal("a refused request wrote a revision", err, revisions)
	}
}

// homeDatabase opens the disposable database, migrates it and empties the
// home and connection records before and after the test.
func homeDatabase(t *testing.T, connection string) *store.DB {
	t.Helper()
	ctx := context.Background()
	db, err := store.Open(ctx, connection)
	if err != nil {
		t.Fatal("fixture unavailable")
	}
	t.Cleanup(func() { db.Close() })
	if err = db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Pool.ExecContext(ctx, emptyHomeTables); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.Pool.ExecContext(context.Background(), emptyHomeTables) })
	return db
}

// G2 through the migrator: once connection records exist, the genesis must
// forward the connection id it is given (the newest connected row of the
// home); without it, home-unverified.
func TestRepositoryHomeGenesisForwardsItsConnection(t *testing.T) {
	connection := os.Getenv("AI_SDLC_TEST_DATABASE_URL")
	if connection == "" {
		t.Skip("requires disposable PostgreSQL")
	}
	homeDatabase(t, connection)
	home := "home/g2-" + strings.ReplaceAll(store.NewID(), "-", "")[:8]
	frozen, _, config, _ := connectPolicies(t, home)
	var none bytes.Buffer
	if err := recordRepositoryConnection(strings.NewReader(connectionInput(map[string]any{"databaseURL": connection, "policyJSON": frozen,
		"intakeConfigJSON": config, "actor": "repository-rotate", "reason": "test"})), &none); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := inspectRepositoryHome(strings.NewReader(connectionInput(map[string]any{"databaseURL": connection, "planDigest": ""})), &out); err != nil {
		t.Fatal(err)
	}
	var inspection HomeInspectionReport
	if json.Unmarshal(out.Bytes(), &inspection) != nil || inspection.Served == nil || inspection.Served.ID == "" {
		t.Fatal("the inspection does not name the served row")
	}
	genesis := map[string]any{"databaseURL": connection, "repository": home, "optionsDigest": strings.Repeat("3", 64), "connectionID": "",
		"actor": "gh:operator", "reason": "genesis"}
	out.Reset()
	if err := recordHomeGenesis(strings.NewReader(connectionInput(genesis)), &out); err == nil || err.Error() != "repository home genesis denied: home-unverified" {
		t.Fatal("a genesis without its connection was not refused as such once records exist", err)
	}
	genesis["connectionID"] = inspection.Served.ID
	out.Reset()
	var revision HomeRevisionReport
	if err := recordHomeGenesis(strings.NewReader(connectionInput(genesis)), &out); err != nil || json.Unmarshal(out.Bytes(), &revision) != nil ||
		revision.Revision.ConnectionID != inspection.Served.ID || revision.Revision.Epoch != 1 {
		t.Fatal("the G2 genesis did not record its connection", err)
	}
}

// Each named store refusal maps to its own suffix, the one the store's
// message ends with; a wrapped refusal keeps it; any other error is the
// plain denial.
func TestRepositoryHomeRefusalSuffixes(t *testing.T) {
	named := []error{store.ErrHomeChainExists, store.ErrHomeUnverified, store.ErrHomeNoChain, store.ErrHomeAlready, store.ErrHomeEvaluation,
		store.ErrHomeNotServed, store.ErrHomeConnectPlanActive, store.ErrHomePlanOtherActive, store.ErrHomePlanUnknown, store.ErrHomePlanAborted,
		store.ErrHomePlanDone, store.ErrHomePlanMismatch, store.ErrHomeChanged, store.ErrHomeNotAllowed, store.ErrHomeRevoked, store.ErrHomeWork}
	if len(homeRefusals) != len(named) {
		t.Fatal("the suffix map and the named refusals differ in number")
	}
	seen := map[string]bool{}
	for _, err := range named {
		suffix, ok := homeRefusals[err]
		if !ok || seen[suffix] || !strings.HasSuffix(err.Error(), ": "+suffix) {
			t.Fatal("a named refusal has no suffix of its own, or another than its message's:", err, suffix)
		}
		seen[suffix] = true
		if got := homeRefusal("denied", fmt.Errorf("context: %w", err)); got.Error() != "denied: "+suffix {
			t.Fatal("a wrapped refusal lost its suffix", got)
		}
	}
	for _, err := range []error{store.ErrHome, store.ErrConnectNotAllowed, fmt.Errorf("driver: secret-sentinel")} {
		if got := homeRefusal("denied", err); got.Error() != "denied" {
			t.Fatal("an unnamed error carried a suffix or leaked", got)
		}
	}
	if connectRefusals[store.ErrConnectPlanHomeActive] != "home-plan-active" {
		t.Fatal("the connect plan registration does not name an active set-home plan")
	}
}

// Against a real database, through the migrator operations: chain none
// before the genesis, a G1 genesis, chain-exists, not-served, a plan on the
// connected target, not-allowed until the allowlist pins the manifest, then
// the set-home records epoch 2 and the inspection reads the done plan.
func TestRepositoryHomeAgainstRealDatabase(t *testing.T) {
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
	if _, err = db.Pool.ExecContext(ctx, emptyHomeTables); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.Pool.ExecContext(context.Background(), emptyHomeTables) })
	commands := map[string]homeCommand{}
	for _, c := range homeCommands() {
		commands[c.name] = c
	}
	run := func(name string, input map[string]any) (bytes.Buffer, error) {
		t.Helper()
		var out bytes.Buffer
		input["databaseURL"] = connection
		err := commands[name].run(strings.NewReader(connectionInput(input)), &out)
		if err != nil && out.Len() != 0 {
			t.Fatal("a refused command wrote output")
		}
		return out, err
	}
	suffix := strings.ReplaceAll(store.NewID(), "-", "")[:8]
	home, target := "home/a-"+suffix, "home/b-"+suffix
	plan, options := strings.Repeat("1", 64), strings.Repeat("2", 64)
	out, err := run("inspect-repository-home", map[string]any{"planDigest": ""})
	var inspection HomeInspectionReport
	if err != nil || json.Unmarshal(out.Bytes(), &inspection) != nil || inspection.Version != HomeInspectionVersion || inspection.Chain != store.HomeChainNone {
		t.Fatal("an installation without a chain did not read chain none", err)
	}
	genesis := map[string]any{"repository": home, "optionsDigest": options, "connectionID": "", "actor": "gh:operator", "reason": "genesis"}
	out, err = run("record-home-genesis", genesis)
	var revision HomeRevisionReport
	if err != nil || json.Unmarshal(out.Bytes(), &revision) != nil || revision.Version != HomeRevisionVersion || revision.Revision.Epoch != 1 {
		t.Fatal("the genesis was not recorded", err)
	}
	genesis["repository"] = target
	if _, err := run("record-home-genesis", genesis); err == nil || err.Error() != "repository home genesis denied: chain-exists" {
		t.Fatal("a second genesis was not refused as such", err)
	}
	register := map[string]any{"planDigest": plan, "target": target, "actor": "gh:operator"}
	if _, err := run("register-home-plan", register); err == nil || err.Error() != "repository home plan registration denied: not-served" {
		t.Fatal("a target not served was not refused as such", err)
	}
	frozen, _, config, parsed := connectPolicies(t, target)
	var none bytes.Buffer
	if err := recordRepositoryConnection(strings.NewReader(connectionInput(map[string]any{"databaseURL": connection, "policyJSON": frozen,
		"intakeConfigJSON": config, "actor": "repository-rotate", "reason": "test"})), &none); err != nil {
		t.Fatal(err)
	}
	out, err = run("register-home-plan", register)
	var registered HomePlanReport
	if err != nil || json.Unmarshal(out.Bytes(), &registered) != nil || registered.Version != HomePlanVersion || registered.Plan.State != store.HomePlanActive {
		t.Fatal("the plan did not register", err)
	}
	set := map[string]any{"planDigest": plan, "manifestSHA256": parsed.ProjectSHA256, "optionsDigest": options}
	if _, err := run("set-repository-home", set); err == nil || err.Error() != "repository set-home denied: not-allowed" {
		t.Fatal("a target not allowed was not refused as such", err)
	}
	if _, err := db.RecordRepositoryAllowlist(ctx, store.RepositoryAllowlistChange{Document: store.RepositoryAllowlist{Version: store.RepositoryAllowlistVersion,
		ClusterUID: "00000000-0000-4000-8000-000000000001", Entries: []store.RepositoryAllowlistEntry{{Repository: target, ManifestSHA256: parsed.ProjectSHA256}}},
		PreviousDigest: store.RepositoryAllowlistGenesis, Actor: "gh:operator", Reason: "allow the target"}); err != nil {
		t.Fatal(err)
	}
	out, err = run("set-repository-home", set)
	if err != nil || json.Unmarshal(out.Bytes(), &revision) != nil || revision.Revision.Epoch != 2 || revision.Revision.Repository != target ||
		revision.Revision.Kind != store.HomeSetHome || revision.Revision.OptionsDigest != options || revision.Revision.PlanDigest != plan {
		t.Fatal("the set-home was not recorded", err)
	}
	if _, err := run("abort-home-plan", map[string]any{"planDigest": plan}); err == nil || err.Error() != "repository home plan abort denied: plan-done" {
		t.Fatal("a done plan's abort was not refused as such", err)
	}
	out, err = run("inspect-repository-home", map[string]any{"planDigest": plan})
	inspection = HomeInspectionReport{}
	if err != nil || json.Unmarshal(out.Bytes(), &inspection) != nil || inspection.Head == nil || inspection.Head.Epoch != 2 || inspection.Plan == nil ||
		inspection.Plan.State != store.HomePlanDone {
		t.Fatal("the inspection did not read the new head and the done plan", err)
	}
}

const emptyHomeTables = `ALTER TABLE repository_connections DISABLE TRIGGER repository_connection_no_truncate;
ALTER TABLE repository_connect_plans DISABLE TRIGGER repository_connect_plan_no_truncate;
ALTER TABLE repository_allowlist_revisions DISABLE TRIGGER repository_allowlist_revision_no_truncate;
ALTER TABLE repository_home_plans DISABLE TRIGGER repository_home_plan_no_truncate;
ALTER TABLE repository_home_revisions DISABLE TRIGGER repository_home_revision_no_truncate;
TRUNCATE repository_home_plans, repository_home_revisions, repository_connect_plans, repository_connections, repository_allowlist_revisions;
ALTER TABLE repository_home_revisions ENABLE TRIGGER repository_home_revision_no_truncate;
ALTER TABLE repository_home_plans ENABLE TRIGGER repository_home_plan_no_truncate;
ALTER TABLE repository_allowlist_revisions ENABLE TRIGGER repository_allowlist_revision_no_truncate;
ALTER TABLE repository_connect_plans ENABLE TRIGGER repository_connect_plan_no_truncate;
ALTER TABLE repository_connections ENABLE TRIGGER repository_connection_no_truncate;`
