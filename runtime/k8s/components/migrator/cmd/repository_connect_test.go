package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/intake"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// connectPolicies is one policy frozen and unfrozen (connectionFixture's
// bootstrap policy is frozen), as JSON, with the parsed unfrozen policy.
func connectPolicies(t *testing.T, repository string) (string, string, string, authority.Policy) {
	t.Helper()
	frozen, config, parsed, _ := connectionFixture(t, repository)
	parsed.Freeze = false
	unfrozen, _ := json.Marshal(parsed)
	return frozen, string(unfrozen), config, parsed
}

// The policy pair is compared as generic JSON objects: equal but for
// freeze, frozen true, unfrozen false or absent. A struct comparison would
// miss a key the struct does not know; this does not.
func TestFreezeVariantComparesGenericObjects(t *testing.T) {
	for name, pair := range map[string][2]string{
		"freeze only":          {`{"a":1,"freeze":true}`, `{"a":1,"freeze":false}`},
		"freeze absent":        {`{"a":1,"freeze":true}`, `{"a":1}`},
		"nested equal":         {`{"a":{"b":[1,2]},"freeze":true}`, `{"a":{"b":[1,2]},"freeze":false}`},
		"large number kept":    {`{"n":12345678901234567890,"freeze":true}`, `{"n":12345678901234567890,"freeze":false}`},
		"key order irrelevant": {`{"freeze":true,"a":1,"b":2}`, `{"b":2,"a":1,"freeze":false}`},
	} {
		if !freezeVariant(pair[0], pair[1]) {
			t.Fatal("a freeze-only pair was refused:", name)
		}
	}
	for name, pair := range map[string][2]string{
		"other key differs":   {`{"a":1,"freeze":true}`, `{"a":2,"freeze":false}`},
		"unknown key added":   {`{"a":1,"freeze":true}`, `{"a":1,"x":0,"freeze":false}`},
		"unknown key dropped": {`{"a":1,"x":0,"freeze":true}`, `{"a":1,"freeze":false}`},
		"frozen not frozen":   {`{"a":1,"freeze":false}`, `{"a":1,"freeze":false}`},
		"frozen absent":       {`{"a":1}`, `{"a":1,"freeze":false}`},
		"unfrozen frozen":     {`{"a":1,"freeze":true}`, `{"a":1,"freeze":true}`},
		"freeze not boolean":  {`{"a":1,"freeze":"true"}`, `{"a":1}`},
		"number differs":      {`{"n":12345678901234567890,"freeze":true}`, `{"n":12345678901234567891,"freeze":false}`},
		"not an object":       {`[1]`, `{"a":1}`},
		"trailing document":   {`{"a":1,"freeze":true}{}`, `{"a":1}`},
		"null":                {`null`, `{"a":1}`},
	} {
		if freezeVariant(pair[0], pair[1]) {
			t.Fatal("a pair that is not one policy frozen and unfrozen was admitted:", name)
		}
	}
}

// policy-revision answers with Go's revision (which covers freeze), so
// the installer never re-implements it; malformed input is refused echoing
// nothing.
func TestPolicyRevisionReportsGoRevision(t *testing.T) {
	frozen, unfrozen, _, parsed := connectPolicies(t, "example/ai-sdlc-eval-go")
	revision := func(policy string) PolicyRevisionReport {
		t.Helper()
		var out bytes.Buffer
		if err := policyRevision(strings.NewReader(connectionInput(map[string]any{"policyJSON": policy})), &out); err != nil {
			t.Fatal(err)
		}
		var report PolicyRevisionReport
		if err := json.Unmarshal(out.Bytes(), &report); err != nil {
			t.Fatal(err)
		}
		return report
	}
	a, b := revision(frozen), revision(unfrozen)
	if b.Revision != parsed.Revision() || b.Freeze || !a.Freeze || a.Revision == b.Revision || a.Repository != "example/ai-sdlc-eval-go" ||
		a.ProjectSHA256 != parsed.ProjectSHA256 || a.Version != PolicyRevisionVersion {
		t.Fatal("policy-revision did not report Go's revisions", a, b)
	}
	for _, input := range []string{`{}`, `null`, `{"policyJSON":"{}"}`, `{"policyJSON":"x","extra":1}`, strings.Repeat(" ", 256*1024+1)} {
		var out bytes.Buffer
		if err := policyRevision(strings.NewReader(input), &out); err == nil || err.Error() != "policy revision denied" || out.Len() != 0 {
			t.Fatal("malformed policy-revision input was not refused", err)
		}
	}
}

// binding-digests (#1757 S7c) reports the revision and intake digest Go
// records in a connection row, for an intake configuration valid for the
// policy's repository; anything else is refused with one message.
func TestBindingDigestsReportsGoDigests(t *testing.T) {
	frozen, unfrozen, config, parsed := connectPolicies(t, "example/ai-sdlc-eval-go")
	digests := func(policy string) BindingDigestsReport {
		t.Helper()
		var out bytes.Buffer
		if err := bindingDigests(strings.NewReader(connectionInput(map[string]any{"policyJSON": policy, "intakeConfigJSON": config})), &out); err != nil {
			t.Fatal(err)
		}
		var report BindingDigestsReport
		if err := json.Unmarshal(out.Bytes(), &report); err != nil {
			t.Fatal(err)
		}
		return report
	}
	var decoded intake.Config
	if err := json.Unmarshal([]byte(config), &decoded); err != nil {
		t.Fatal(err)
	}
	a, b := digests(frozen), digests(unfrozen)
	if b.Revision != parsed.Revision() || b.Freeze || !a.Freeze || a.Revision == b.Revision || a.IntakeDigest != decoded.Digest() ||
		b.IntakeDigest != a.IntakeDigest || a.Repository != "example/ai-sdlc-eval-go" || a.ProjectSHA256 != parsed.ProjectSHA256 ||
		a.Version != BindingDigestsVersion {
		t.Fatal("binding-digests did not report Go's digests", a, b)
	}
	_, _, other, _ := connectPolicies(t, "example/ai-sdlc-eval-other")
	// X15 (#1781 delta audit): the intake configuration is decoded
	// strictly. intake.Config has no nested object, so the unknown field is
	// one json.Unmarshal would ignore at the top level; a trailing second
	// document is refused too.
	var generic map[string]any
	if err := json.Unmarshal([]byte(config), &generic); err != nil {
		t.Fatal(err)
	}
	generic["unknownField"] = map[string]any{"nested": true}
	unknown, _ := json.Marshal(generic)
	for _, input := range []string{connectionInput(map[string]any{"policyJSON": frozen, "intakeConfigJSON": string(unknown)}),
		connectionInput(map[string]any{"policyJSON": frozen, "intakeConfigJSON": config + config})} {
		var out bytes.Buffer
		if err := bindingDigests(strings.NewReader(input), &out); err == nil || err.Error() != "binding digests denied" || out.Len() != 0 {
			t.Fatal("an intake configuration with an unknown field was not refused", err)
		}
	}
	for _, input := range []string{`{}`, `null`, connectionInput(map[string]any{"policyJSON": frozen}),
		connectionInput(map[string]any{"policyJSON": frozen, "intakeConfigJSON": other}),
		connectionInput(map[string]any{"policyJSON": "{}", "intakeConfigJSON": config}),
		connectionInput(map[string]any{"policyJSON": frozen, "intakeConfigJSON": config, "extra": 1}), strings.Repeat(" ", 512*1024+1)} {
		var out bytes.Buffer
		if err := bindingDigests(strings.NewReader(input), &out); err == nil || err.Error() != "binding digests denied" || out.Len() != 0 {
			t.Fatal("malformed binding-digests input was not refused", err)
		}
	}
}

// Malformed requests are refused before any database is opened, echoing
// nothing; a policy pair that is not one policy frozen and unfrozen is
// refused with its own suffix.
func TestRepositoryConnectRejectsMalformedPrivateInput(t *testing.T) {
	frozen, unfrozen, config, parsed := connectPolicies(t, "example/ai-sdlc-eval-go")
	_, _, otherConfig, _ := connectPolicies(t, "example/home")
	digest := strings.Repeat("d", 64)
	base := map[string]any{"databaseURL": "postgres://private-sentinel@[invalid", "planDigest": digest, "frozenPolicyJSON": frozen,
		"policyJSON": unfrozen, "intakeConfigJSON": config, "manifestSHA256": digest}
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
	for _, input := range []string{`{}`, `null`, strings.Repeat(" ", 512*1024+1), with("databaseURL", ""), with("frozenPolicyJSON", "{}"),
		with("policyJSON", "{}"), with("intakeConfigJSON", otherConfig), with("extra", 1), with("planDigest", nil), with("manifestSHA256", nil), connectionInput(base)} {
		var out bytes.Buffer
		err := connectRepository(strings.NewReader(input), &out)
		if err == nil || err.Error() != "repository connect denied" || out.Len() != 0 || strings.Contains(err.Error(), "sentinel") {
			t.Fatal("invalid connect input leaked or succeeded", err)
		}
	}
	other := parsed
	other.Environment = "ai-sdlc-other"
	otherJSON, _ := json.Marshal(other)
	for name, pair := range map[string][2]string{
		"both frozen":    {frozen, frozen},
		"both unfrozen":  {unfrozen, unfrozen},
		"swapped":        {unfrozen, frozen},
		"other document": {frozen, string(otherJSON)},
	} {
		var out bytes.Buffer
		err := connectRepository(strings.NewReader(connectionInput(map[string]any{"databaseURL": base["databaseURL"],
			"planDigest": digest, "frozenPolicyJSON": pair[0], "policyJSON": pair[1], "intakeConfigJSON": config, "manifestSHA256": digest})), &out)
		if err == nil || err.Error() != "repository connect denied: not-frozen-variant" || out.Len() != 0 {
			t.Fatal("a policy pair that is not a freeze variant was not refused as such:", name, err)
		}
	}
	for _, command := range []func(*strings.Reader, *bytes.Buffer) error{
		func(r *strings.Reader, w *bytes.Buffer) error { return registerConnectPlan(r, w) },
		func(r *strings.Reader, w *bytes.Buffer) error { return abortConnectPlan(r, w) },
		func(r *strings.Reader, w *bytes.Buffer) error { return inspectConnectPlan(r, w) },
	} {
		for _, input := range []string{`{}`, `null`, `{"databaseURL":"","planDigest":"` + digest + `"}`, `{"databaseURL":"x","planDigest":"` + digest + `","extra":1}`,
			strings.Repeat(" ", 16*1024+1)} {
			var out bytes.Buffer
			if err := command(strings.NewReader(input), &out); err == nil || out.Len() != 0 || strings.Contains(err.Error(), ":") {
				t.Fatal("invalid connect plan input was not refused plainly", input, err)
			}
		}
	}
}

// Against a real database, through the migrator operations: a plan
// registers on the unbound installation, a rotation's record is refused
// (": unbound"), the inspection reads the active plan, the abort fences the
// record (": plan-aborted"), a second plan connects the allowed target, and
// the report names Go's revisions.
func TestRepositoryConnectAgainstRealDatabase(t *testing.T) {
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
	empty := `ALTER TABLE repository_connections DISABLE TRIGGER repository_connection_no_truncate;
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
	if _, err = db.Pool.ExecContext(ctx, empty); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.Pool.ExecContext(context.Background(), empty) })
	suffix := strings.ReplaceAll(store.NewID(), "-", "")[:8]
	parked, target := "connect/home-"+suffix, "connect/ai-sdlc-eval-"+suffix
	parkedFrozen, _, parkedConfig, _ := connectPolicies(t, parked)
	targetFrozen, targetPolicy, targetConfig, targetParsed := connectPolicies(t, target)
	run := func(command func(*strings.Reader, *bytes.Buffer) error, input map[string]any) (bytes.Buffer, error) {
		t.Helper()
		var out bytes.Buffer
		err := command(strings.NewReader(connectionInput(input)), &out)
		if err != nil && out.Len() != 0 {
			t.Fatal("a refused command wrote output")
		}
		return out, err
	}
	record := func(r *strings.Reader, w *bytes.Buffer) error { return recordRepositoryConnection(r, w) }
	unbind := func(r *strings.Reader, w *bytes.Buffer) error { return unbindRepository(r, w) }
	register := func(r *strings.Reader, w *bytes.Buffer) error { return registerConnectPlan(r, w) }
	abort := func(r *strings.Reader, w *bytes.Buffer) error { return abortConnectPlan(r, w) }
	inspect := func(r *strings.Reader, w *bytes.Buffer) error { return inspectConnectPlan(r, w) }
	connect := func(r *strings.Reader, w *bytes.Buffer) error { return connectRepository(r, w) }
	parkedInput := map[string]any{"databaseURL": connection, "policyJSON": parkedFrozen, "intakeConfigJSON": parkedConfig, "actor": "repository-rotate", "reason": "test"}
	if _, err := run(record, parkedInput); err != nil {
		t.Fatal(err)
	}
	if _, err := run(unbind, map[string]any{"databaseURL": connection, "policyJSON": parkedFrozen, "intakeConfigJSON": parkedConfig,
		"actor": "repository-disconnect", "reason": "unbind"}); err != nil {
		t.Fatal(err)
	}
	// A rotation's record is refused while unbound, with its suffix.
	if _, err := run(record, parkedInput); err == nil || err.Error() != "repository connection denied: unbound" {
		t.Fatal("a rotation's record was not refused while unbound", err)
	}
	first, second := strings.Repeat("1", 64), strings.Repeat("2", 64)
	if _, err := run(register, map[string]any{"databaseURL": connection, "planDigest": first, "source": target, "target": parked}); err == nil ||
		err.Error() != "repository connect plan registration denied: not-unbound" {
		t.Fatal("a plan from a repository not parked was not refused as such", err)
	}
	out, err := run(register, map[string]any{"databaseURL": connection, "planDigest": first, "source": parked, "target": target})
	var plan ConnectPlanReport
	if err != nil || json.Unmarshal(out.Bytes(), &plan) != nil || plan.Version != ConnectPlanVersion || plan.Plan.State != store.ConnectPlanActive {
		t.Fatal("the plan did not register", err, plan)
	}
	if _, err := run(register, map[string]any{"databaseURL": connection, "planDigest": second, "source": parked, "target": target}); err == nil ||
		err.Error() != "repository connect plan registration denied: other-active" {
		t.Fatal("a second active plan was not refused as such", err)
	}
	out, err = run(inspect, map[string]any{"databaseURL": connection, "planDigest": first})
	var inspection ConnectInspectionReport
	if err != nil || json.Unmarshal(out.Bytes(), &inspection) != nil || inspection.Plan == nil || inspection.Plan.State != store.ConnectPlanActive ||
		!inspection.UnboundCurrent || inspection.Version != ConnectInspectionVersion {
		t.Fatal("the inspection did not read the active plan", err, inspection)
	}
	// The reviewed manifest's digest (the installer's manifest_digest): what
	// the allowlist entry pins, not the compiled project digest.
	reviewed := strings.Repeat("5", 64)
	connectInput := func(digest string) map[string]any {
		return map[string]any{"databaseURL": connection, "planDigest": digest, "frozenPolicyJSON": targetFrozen, "policyJSON": targetPolicy,
			"intakeConfigJSON": targetConfig, "manifestSHA256": reviewed}
	}
	// Not allowed: the target was never served and is not in the allowlist.
	if _, err := run(connect, connectInput(first)); err == nil || err.Error() != "repository connect denied: not-allowed" {
		t.Fatal("a target not allowed was not refused as such", err)
	}
	if _, err := run(abort, map[string]any{"databaseURL": connection, "planDigest": first}); err != nil {
		t.Fatal(err)
	}
	if _, err := run(connect, connectInput(first)); err == nil || err.Error() != "repository connect denied: plan-aborted" {
		t.Fatal("an aborted plan was not refused as such", err)
	}
	if _, err := run(abort, map[string]any{"databaseURL": connection, "planDigest": second}); err == nil ||
		err.Error() != "repository connect plan abort denied: plan-unknown" {
		t.Fatal("an unknown plan's abort was not refused as such", err)
	}
	// Allow the target with the policy's manifest, register a second plan
	// and connect.
	if _, err := db.RecordRepositoryAllowlist(ctx, store.RepositoryAllowlistChange{Document: store.RepositoryAllowlist{Version: store.RepositoryAllowlistVersion,
		ClusterUID: "00000000-0000-4000-8000-000000000001", Entries: []store.RepositoryAllowlistEntry{{Repository: target, ManifestSHA256: reviewed}}},
		PreviousDigest: store.RepositoryAllowlistGenesis, Actor: "gh:operator", Reason: "allow the target"}); err != nil {
		t.Fatal(err)
	}
	if _, err := run(register, map[string]any{"databaseURL": connection, "planDigest": second, "source": parked, "target": target}); err != nil {
		t.Fatal(err)
	}
	// The intake configuration must name the target (the policy's
	// repository): the parked repository's is refused before the store,
	// and the plan stays active.
	wrongIntake := connectInput(second)
	wrongIntake["intakeConfigJSON"] = parkedConfig
	if _, err := run(connect, wrongIntake); err == nil || err.Error() != "repository connect denied" {
		t.Fatal("an intake configuration of another repository was not refused", err)
	}
	out, err = run(inspect, map[string]any{"databaseURL": connection, "planDigest": second})
	inspection = ConnectInspectionReport{}
	if err != nil || json.Unmarshal(out.Bytes(), &inspection) != nil || inspection.Plan == nil || inspection.Plan.State != store.ConnectPlanActive ||
		inspection.Served == nil || inspection.Served.State != store.RepositoryUnbound || inspection.Served.IntakeDigest == "" ||
		inspection.Served.AuthorityRevision == "" || inspection.Served.ProjectSHA256 == "" {
		t.Fatal("a refused connect changed the plan, or the inspection does not carry the unbound binding", err, inspection)
	}
	out, err = run(connect, connectInput(second))
	var report ConnectRepositoryReport
	if err != nil || json.Unmarshal(out.Bytes(), &report) != nil || report.Version != ConnectRepositoryVersion || report.State != store.RepositoryConnected ||
		report.Repository != target || report.AuthorityRevision != targetParsed.Revision() || report.Recovered || report.ConnectionID == "" {
		t.Fatal("the connect did not record the target", err, report)
	}
	var frozenParsed authority.Policy
	_ = json.Unmarshal([]byte(targetFrozen), &frozenParsed)
	if report.FrozenRevision != frozenParsed.Revision() || report.FrozenRevision == report.AuthorityRevision {
		t.Fatal("the report did not name the frozen revision", report)
	}
	out, err = run(connect, connectInput(second))
	if err != nil || json.Unmarshal(out.Bytes(), &report) != nil || !report.Recovered {
		t.Fatal("a retried connect was not recovered", err, report)
	}
	// Bound again: a rotation's record is admitted (twin of ": unbound").
	if _, err := run(record, map[string]any{"databaseURL": connection, "policyJSON": targetFrozen, "intakeConfigJSON": targetConfig,
		"actor": "repository-rotate", "reason": "test"}); err != nil {
		t.Fatal("a bound installation refused a rotation's record", err)
	}
}
