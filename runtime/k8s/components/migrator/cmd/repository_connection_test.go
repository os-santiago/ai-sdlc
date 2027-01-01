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

func connectionFixture(t *testing.T, repository string) (string, string, authority.Policy, intake.Config) {
	t.Helper()
	m, err := authority.Bootstrap(repository, "ai-sdlc-production")
	if err != nil {
		t.Fatal(err)
	}
	policy := m.Policy
	policy.ProjectSHA256 = strings.Repeat("c", 64)
	config := intake.Config{Version: 1, Repository: repository, BaseBranch: "main", TriggerLabel: "ai-sdlc:ready",
		AuthorizedActorIDs: []int64{42}, PollSeconds: 60, MaxPages: 2}
	rawPolicy, _ := json.Marshal(policy)
	rawConfig, _ := json.Marshal(config)
	return string(rawPolicy), string(rawConfig), policy, config
}

func connectionInput(fields map[string]any) string {
	raw, _ := json.Marshal(fields)
	return string(raw)
}

// Malformed input and documents that do not bind one repository are refused
// with one message that echoes nothing, before any database is opened.
func TestRepositoryConnectionRejectsMalformedPrivateInput(t *testing.T) {
	policy, config, _, _ := connectionFixture(t, "example/home")
	_, otherConfig, _, _ := connectionFixture(t, "example/ai-sdlc-eval-go")
	var unbound authority.Policy
	_ = json.Unmarshal([]byte(policy), &unbound)
	unbound.ProjectSHA256 = ""
	rawUnbound, _ := json.Marshal(unbound)
	base := map[string]any{"databaseURL": "postgres://private-sentinel@[invalid", "policyJSON": policy, "intakeConfigJSON": config,
		"actor": "repository-rotate", "reason": "rotation 0123"}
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
	for _, input := range []string{`{}`, `null`, `[]`, strings.Repeat(" ", 256*1024+1),
		with("databaseURL", nil), with("databaseURL", ""), with("policyJSON", "{}"), with("policyJSON", string(rawUnbound)),
		with("intakeConfigJSON", otherConfig), with("intakeConfigJSON", "{}"), with("actor", "-leading"), with("actor", ""),
		with("reason", ""), with("reason", "line\nbreak"), with("extra", true),
		// A well-formed request whose connection cannot be opened.
		connectionInput(base)} {
		var output bytes.Buffer
		err := recordRepositoryConnection(strings.NewReader(input), &output)
		if err == nil || err.Error() != "repository connection denied" || output.Len() != 0 {
			t.Fatal("invalid input leaked private data or emitted success", err)
		}
	}
}

// Against a real database the row names the policy's repository and the
// digests the runtime derives, and it makes the repository the served one.
func TestRepositoryConnectionAgainstRealDatabase(t *testing.T) {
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
	repository := "connection/ai-sdlc-eval-" + strings.ReplaceAll(store.NewID(), "-", "")[:8]
	policy, config, parsed, intakeConfig := connectionFixture(t, repository)
	// With a working connection, documents that do not bind one repository
	// are still refused and write nothing: an intake configuration of another
	// repository, and a policy with no project binding.
	_, otherConfig, _, _ := connectionFixture(t, repository+"-other")
	unbound := parsed
	unbound.ProjectSHA256 = ""
	rawUnbound, _ := json.Marshal(unbound)
	for _, bad := range []map[string]any{
		{"databaseURL": connection, "policyJSON": policy, "intakeConfigJSON": otherConfig, "actor": "repository-rotate", "reason": "r"},
		{"databaseURL": connection, "policyJSON": string(rawUnbound), "intakeConfigJSON": config, "actor": "repository-rotate", "reason": "r"},
	} {
		var refused bytes.Buffer
		if err := recordRepositoryConnection(strings.NewReader(connectionInput(bad)), &refused); err == nil || refused.Len() != 0 {
			t.Fatal("a document that does not bind the repository was recorded")
		}
	}
	var none int
	if err := db.Pool.QueryRowContext(ctx, `SELECT count(*) FROM public.repository_connections WHERE repository=$1`, repository).Scan(&none); err != nil || none != 0 {
		t.Fatal("a refused connection wrote a row", none, err)
	}
	raw := connectionInput(map[string]any{"databaseURL": connection, "policyJSON": policy, "intakeConfigJSON": config,
		"actor": "repository-rotate", "reason": "rotation plan 0123"})
	var output bytes.Buffer
	if err = recordRepositoryConnection(strings.NewReader(raw), &output); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(output.String(), "postgres://") || strings.Contains(output.String(), connection) {
		t.Fatal("the report echoed the connection")
	}
	var report RepositoryConnectionReport
	if err := authority.DecodeStrict(output.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report != (RepositoryConnectionReport{Version: RepositoryConnectionVersion, State: store.RepositoryConnected, Repository: repository,
		AuthorityRevision: parsed.Revision(), ProjectSHA256: parsed.ProjectSHA256, IntakeDigest: intakeConfig.Digest()}) {
		t.Fatal("report", output.String())
	}
	var served, revision, intakeDigest string
	if err := db.Pool.QueryRowContext(ctx, `SELECT repository,authority_revision,intake_digest FROM public.repository_connections
 WHERE state='connected' ORDER BY at DESC,id LIMIT 1`).Scan(&served, &revision, &intakeDigest); err != nil {
		t.Fatal(err)
	}
	if served != repository || revision != parsed.Revision() || intakeDigest != intakeConfig.Digest() {
		t.Fatal("the newest connected row does not name the rebind")
	}
}

// The rotation tests' stubbed migrator (tools/fixtures/rotation_fake_tools.py)
// connects only policies this command would accept: their policy fixture,
// with the repositories, environment, autonomy, freeze and project digest
// they substitute, must pass authority.Policy.Validate.
func TestRotationPolicyFixtureIsValid(t *testing.T) {
	raw, err := os.ReadFile("../../../../../tools/fixtures/rotation_policy.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, repository := range []string{"os-santiago/quarkus-super-heroes", "os-santiago/ai-sdlc-eval-go-20261222a", "os-santiago/other"} {
		var policy authority.Policy
		if err := authority.DecodeStrict(raw, &policy); err != nil {
			t.Fatal(err)
		}
		policy.Repository, policy.Environment, policy.Autonomy, policy.Freeze = repository, "ai-sdlc-production", "auto-merge-low", false
		policy.ProjectSHA256 = strings.Repeat("d", 64)
		if err := policy.Validate(); err != nil {
			t.Fatal(repository, err)
		}
	}
}
